// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package openinference

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
	pb "github.com/scc-digitalhub/digitalhub-serverless/pkg/proto/inference/v2"
)

// translator serves the gRPC inference service in front of a workload that
// has the REST API of the protocol only. Each call becomes the REST request
// that means the same, to the workload; nothing is answered by the gateway
// itself. The conversion of tensors is the one of the event path, but for
// BYTES tensors that are not text: a function is given those in base64, with
// a parameter that says so, which is a convention of this gateway and of
// MLServer that other servers do not know. A server is given them as bytes,
// with the binary data extension of the protocol, which Triton and KServe
// implement.
type translator struct {
	pb.UnimplementedGRPCInferenceServiceServer
	configuration *Configuration
	upstream      core.HTTPUpstream
	client        *http.Client
	pipeline      pipeline.Pipeline
	logger        *slog.Logger
	converter     *grpcInferenceServer
}

func newTranslator(configuration *Configuration, upstream core.HTTPUpstream, calls pipeline.Pipeline, logger *slog.Logger) *grpc.Server {
	t := &translator{
		configuration: configuration, upstream: upstream, pipeline: calls, logger: logger,
		client: &http.Client{
			Transport:     upstream.Transport(),
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		converter: &grpcInferenceServer{trigger: &openInference{configuration: configuration, logger: logger}},
	}
	server := grpc.NewServer(grpc.MaxRecvMsgSize(512 * 1024 * 1024))
	pb.RegisterGRPCInferenceServiceServer(server, t)
	return server
}

// modelPath is the REST path of a model, with its version when one is named.
func modelPath(name, version string) string {
	path := "/v2/models/" + url.PathEscape(name)
	if version != "" {
		path += "/versions/" + url.PathEscape(version)
	}
	return path
}

// checkModel refuses the names that cannot be a part of a path: an empty
// one, and the two that mean "here" and "up" in a path, which would make the
// request one for another route of the workload.
func checkModel(name, version string) error {
	switch {
	case name == "":
		return status.Error(codes.InvalidArgument, "the name of the model is required")
	case name == "." || name == "..":
		return status.Errorf(codes.InvalidArgument, "%q is not the name of a model", name)
	case version == "." || version == "..":
		return status.Errorf(codes.InvalidArgument, "%q is not the version of a model", version)
	}
	return nil
}

// The binary data extension of the protocol: tensors as bytes after the
// JSON of a request or of an answer, whose length this header gives.
const (
	binaryHeader     = "Inference-Header-Content-Length"
	binarySize       = "binary_data_size"
	binaryOutputFlag = "binary_data_output"
)

// answered is the answer of the workload to one REST request.
type answered struct {
	status int
	body   []byte
	// jsonLength is the length of the JSON at the start of the body when
	// tensors follow it as bytes, and -1 for a body that is all JSON
	jsonLength int
}

// request sends one REST request to the workload, through the pipeline, and
// returns its answer. headers are added to the request. The error is a
// failure of the gateway, as a gRPC status, with the trailer that says so.
func (t *translator) request(ctx context.Context, operation, method, path string, body []byte, headers map[string]string, model, version string) (*answered, error) {
	carrier := grpcCarrier(ctx)
	call := pipeline.Call{
		Interface: Kind, Name: t.configuration.Name,
		Operation: operation,
		Attributes: append([]attribute.KeyValue{
			attribute.String("rpc.system", "grpc"),
			attribute.String("dh.translated.route", method+" "+path),
		}, modelAttributes(model, version)...),
		Carrier: carrier,
	}
	contentType := "application/json"
	if given := headers["Content-Type"]; given != "" {
		contentType = given
	}
	// The request and the answer as they go to the workload and come back,
	// when content is captured: JSON, which is kept, or tensors as bytes,
	// which are counted.
	var capturer pipeline.ContentCapturer
	if able, can := t.pipeline.(pipeline.ContentCapturer); can {
		capturer = able
		sent := capturer.CaptureBody(pipeline.RequestBody, contentType, "")
		if sent != nil && len(body) > 0 {
			sent.Write(body)
		}
		call.RequestObserver = pipeline.Observers(sent)
	}
	var received lateCapture
	call.ResponseObserver = &received
	answer := &answered{jsonLength: -1}
	err := t.pipeline.Stream(ctx, call, func(ctx context.Context) (int, error) {
		outgoing, err := http.NewRequestWithContext(ctx, method, t.upstream.BaseURL().JoinPath(path).String(), bytes.NewReader(body))
		if err != nil {
			return 0, err
		}
		// what the client sent with the call goes with the request
		if incoming, has := metadata.FromIncomingContext(ctx); has {
			for name, values := range incoming {
				if name == "" || name[0] == ':' || name == "content-type" || name == "user-agent" || name == "te" || strings.HasPrefix(name, "grpc-") || strings.HasSuffix(name, "-bin") {
					continue
				}
				for _, value := range values {
					outgoing.Header.Add(name, value)
				}
			}
		}
		// the context of the span of the gateway, in place of the client's
		for name, value := range carrier {
			outgoing.Header.Set(name, value)
		}
		if body != nil {
			outgoing.Header.Set("Content-Type", contentType)
		}
		for name, value := range headers {
			outgoing.Header.Set(name, value)
		}
		response, err := t.client.Do(outgoing)
		if err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			return 0, fmt.Errorf("%w: %v", core.ErrUpstream, err)
		}
		defer response.Body.Close()
		answer.status = response.StatusCode
		// one byte more than is accepted, to tell an answer that is too
		// large from one that is exactly as large as may be
		if answer.body, err = io.ReadAll(io.LimitReader(response.Body, maxCheckedBody+1)); err != nil {
			return answer.status, fmt.Errorf("%w: %v", core.ErrUpstream, err)
		}
		if len(answer.body) > maxCheckedBody {
			return answer.status, errAnswerTooLarge
		}
		if length := response.Header.Get(binaryHeader); length != "" {
			if answer.jsonLength, err = strconv.Atoi(length); err != nil || answer.jsonLength < 0 || answer.jsonLength > len(answer.body) {
				return answer.status, fmt.Errorf("%w: the answer has %s %q and %d bytes", core.ErrUpstream, binaryHeader, length, len(answer.body))
			}
		}
		if capturer != nil {
			if capture := capturer.CaptureBody(pipeline.ResponseBody, response.Header.Get("Content-Type"), response.Header.Get("Content-Encoding")); capture != nil {
				capture.Write(answer.body)
				received.capture = capture
			}
		}
		return answer.status, nil
	})
	if err != nil {
		if errors.Is(err, errAnswerTooLarge) {
			return nil, status.Error(codes.ResourceExhausted, "the answer of the workload is more than 512 MiB, the most that is converted")
		}
		if reason := core.Reason(err); reason != "" {
			grpc.SetTrailer(ctx, metadata.Pairs(strings.ToLower(core.GatewayErrorHeader), reason)) // nolint: errcheck
		}
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		return nil, inferenceGRPCError(err)
	}
	return answer, nil
}

// errAnswerTooLarge is an answer of the workload that is too large to convert.
var errAnswerTooLarge = errors.New("the answer of the workload is too large")

// lateCapture is the capture of an answer, which is made when its head has
// arrived and says what it is.
type lateCapture struct {
	capture *pipeline.Capture
}

func (l *lateCapture) Write([]byte) {}

func (l *lateCapture) Attributes() []attribute.KeyValue {
	if l.capture == nil {
		return nil
	}
	return l.capture.Attributes()
}

// failed returns the gRPC status of an answer of the workload that is an
// error, with its message, or nil.
func failed(answer *answered) error {
	if code, message, isError := functionError(&core.Response{StatusCode: answer.status, Body: answer.body}); isError {
		return status.Error(grpcCodeFromHTTP(code), message)
	}
	return nil
}

// flag reads a boolean field of an answer, which servers write as
// {"live": true} or leave out, the status saying it all.
func flag(answer *answered, name string, fallback bool) bool {
	var fields map[string]any
	if json.Unmarshal(answer.body, &fields) == nil {
		if value, isBool := fields[name].(bool); isBool {
			return value
		}
	}
	return answer.status < 300 && fallback
}

// ServerLive asks GET /v2/health/live.
func (t *translator) ServerLive(ctx context.Context, _ *pb.ServerLiveRequest) (*pb.ServerLiveResponse, error) {
	answer, err := t.request(ctx, "inference.GRPCInferenceService/ServerLive", http.MethodGet, "/v2/health/live", nil, nil, "", "")
	if err != nil {
		return nil, err
	}
	return &pb.ServerLiveResponse{Live: answer.status < 300 && flag(answer, "live", true)}, nil
}

// ServerReady asks GET /v2/health/ready.
func (t *translator) ServerReady(ctx context.Context, _ *pb.ServerReadyRequest) (*pb.ServerReadyResponse, error) {
	answer, err := t.request(ctx, "inference.GRPCInferenceService/ServerReady", http.MethodGet, "/v2/health/ready", nil, nil, "", "")
	if err != nil {
		return nil, err
	}
	return &pb.ServerReadyResponse{Ready: answer.status < 300 && flag(answer, "ready", true)}, nil
}

// ModelReady asks GET /v2/models/{name}/ready.
func (t *translator) ModelReady(ctx context.Context, req *pb.ModelReadyRequest) (*pb.ModelReadyResponse, error) {
	if err := checkModel(req.GetName(), req.GetVersion()); err != nil {
		return nil, err
	}
	answer, err := t.request(ctx, "inference.GRPCInferenceService/ModelReady", http.MethodGet,
		modelPath(req.GetName(), req.GetVersion())+"/ready", nil, nil, req.GetName(), req.GetVersion())
	if err != nil {
		return nil, err
	}
	return &pb.ModelReadyResponse{Ready: answer.status < 300 && flag(answer, "ready", true)}, nil
}

// ServerMetadata asks GET /v2.
func (t *translator) ServerMetadata(ctx context.Context, _ *pb.ServerMetadataRequest) (*pb.ServerMetadataResponse, error) {
	answer, err := t.request(ctx, "inference.GRPCInferenceService/ServerMetadata", http.MethodGet, "/v2", nil, nil, "", "")
	if err != nil {
		return nil, err
	}
	if err := failed(answer); err != nil {
		return nil, err
	}
	var described ServerMetadataResponse
	if err := json.Unmarshal(answer.body, &described); err != nil {
		return nil, status.Errorf(codes.Internal, "invalid answer of the workload: %v", err)
	}
	return &pb.ServerMetadataResponse{Name: described.Name, Version: described.Version, Extensions: described.Extensions}, nil
}

// ModelMetadata asks GET /v2/models/{name}.
func (t *translator) ModelMetadata(ctx context.Context, req *pb.ModelMetadataRequest) (*pb.ModelMetadataResponse, error) {
	if err := checkModel(req.GetName(), req.GetVersion()); err != nil {
		return nil, err
	}
	answer, err := t.request(ctx, "inference.GRPCInferenceService/ModelMetadata", http.MethodGet,
		modelPath(req.GetName(), req.GetVersion()), nil, nil, req.GetName(), req.GetVersion())
	if err != nil {
		return nil, err
	}
	if err := failed(answer); err != nil {
		return nil, err
	}
	var described ModelMetadataResponse
	if err := json.Unmarshal(answer.body, &described); err != nil {
		return nil, status.Errorf(codes.Internal, "invalid answer of the workload: %v", err)
	}
	tensors := func(described []RESTTensorMetadata) []*pb.TensorMetadata {
		converted := make([]*pb.TensorMetadata, len(described))
		for index, tensor := range described {
			converted[index] = &pb.TensorMetadata{Name: tensor.Name, Datatype: tensor.Datatype, Shape: tensor.Shape}
		}
		return converted
	}
	return &pb.ModelMetadataResponse{
		Name: described.Name, Versions: described.Versions, Platform: described.Platform,
		Inputs: tensors(described.Inputs), Outputs: tensors(described.Outputs),
	}, nil
}

// packBytes writes the elements of a BYTES tensor as the protocol packs
// them, in raw contents and in binary data alike: each one after its length,
// in four bytes, the lowest first.
func packBytes(elements [][]byte) []byte {
	size := 0
	for _, element := range elements {
		size += 4 + len(element)
	}
	packed := make([]byte, 0, size)
	for _, element := range elements {
		packed = binary.LittleEndian.AppendUint32(packed, uint32(len(element)))
		packed = append(packed, element...)
	}
	return packed
}

// binaryInputs takes out of a request the BYTES tensors that JSON cannot
// carry, those with an element that is not valid UTF-8 such as an image, and
// returns them packed, in the order of the inputs. Each is left in the
// request without data and with the size of its bytes, as the binary data
// extension has it.
func binaryInputs(request *RESTInferenceRequest) []byte {
	var packed []byte
	for index := range request.Inputs {
		input := &request.Inputs[index]
		if input.Datatype != "BYTES" {
			continue
		}
		var elements [][]byte
		switch data := input.Data.(type) {
		case []byte:
			elements = [][]byte{data}
		case [][]byte:
			elements = data
		default:
			continue
		}
		text := true
		for _, element := range elements {
			text = text && utf8.Valid(element)
		}
		if text {
			continue
		}
		bytesOfInput := packBytes(elements)
		packed = append(packed, bytesOfInput...)
		if input.Parameters == nil {
			input.Parameters = map[string]any{}
		}
		input.Parameters[binarySize] = len(bytesOfInput)
		input.Data = nil
	}
	return packed
}

// ModelInfer asks POST /v2/models/{name}/infer with the request in the JSON
// form of the protocol, and turns the answer back. A BYTES tensor that is
// not text cannot be written in JSON: it is sent as bytes after the JSON,
// with the binary data extension, and the outputs are then asked for in the
// same form.
func (t *translator) ModelInfer(ctx context.Context, req *pb.ModelInferRequest) (*pb.ModelInferResponse, error) {
	if err := checkModel(req.GetModelName(), req.GetModelVersion()); err != nil {
		return nil, err
	}
	restRequest, err := t.converter.convertGRPCToRESTRequest(req)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	var headers map[string]string
	packed := binaryInputs(restRequest)
	if len(packed) > 0 {
		// A server that takes tensors as bytes gives them back as bytes:
		// its outputs may be no more text than the inputs were.
		if restRequest.Parameters == nil {
			restRequest.Parameters = map[string]any{}
		}
		if _, asked := restRequest.Parameters[binaryOutputFlag]; !asked {
			restRequest.Parameters[binaryOutputFlag] = true
		}
	}
	body, err := Serialize(restRequest)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid tensor values: %v", err)
	}
	if len(packed) > 0 {
		headers = map[string]string{binaryHeader: strconv.Itoa(len(body)), "Content-Type": "application/octet-stream"}
		body = append(body, packed...)
	}
	answer, err := t.request(ctx, "inference.GRPCInferenceService/ModelInfer", http.MethodPost,
		modelPath(req.GetModelName(), req.GetModelVersion())+"/infer", body, headers, req.GetModelName(), req.GetModelVersion())
	if err != nil {
		return nil, err
	}
	if err := failed(answer); err != nil {
		return nil, err
	}
	header, tensors := answer.body, []byte(nil)
	if answer.jsonLength >= 0 {
		header, tensors = answer.body[:answer.jsonLength], answer.body[answer.jsonLength:]
	}
	restResponse, err := Deserialize(header)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "invalid answer of the workload: %v", err)
	}
	// a server that does not repeat the model is asked about the one named
	if restResponse.ModelName == "" {
		restResponse.ModelName = req.GetModelName()
	}
	if restResponse.ModelVersion == "" {
		restResponse.ModelVersion = req.GetModelVersion()
	}
	// raw contents for a client that sent raw contents, as on the event path
	raw := len(req.GetRawInputContents()) > 0
	grpcResponse, err := t.response(restResponse, tensors, req.GetId(), raw)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "invalid answer of the workload: %v", err)
	}
	return grpcResponse, nil
}

// response turns the answer of the workload into the gRPC one. Outputs that
// came as bytes after the JSON are in tensors, in the order of the outputs,
// each as long as its binary_data_size says: they are the raw contents of
// gRPC as they are.
func (t *translator) response(answer *RESTInferenceResponse, tensors []byte, requestID string, raw bool) (*pb.ModelInferResponse, error) {
	binaryOutputs := map[int][]byte{}
	var written RESTInferenceResponse = *answer
	written.Outputs = nil
	for index, output := range answer.Outputs {
		size, isBinary, err := binarySizeOf(output.Parameters)
		if err != nil {
			return nil, fmt.Errorf("output %q: %w", output.Name, err)
		}
		if !isBinary {
			written.Outputs = append(written.Outputs, output)
			continue
		}
		if size > len(tensors) {
			return nil, fmt.Errorf("output %q: %d bytes are announced and %d are left", output.Name, size, len(tensors))
		}
		if err := checkPacked(output.Datatype, output.Shape, tensors[:size]); err != nil {
			return nil, fmt.Errorf("output %q: %w", output.Name, err)
		}
		binaryOutputs[index] = tensors[:size:size]
		tensors = tensors[size:]
	}
	if len(tensors) != 0 {
		return nil, fmt.Errorf("%d bytes after the last output", len(tensors))
	}
	if len(binaryOutputs) == 0 {
		return t.converter.convertRESTToGRPCResponse(answer, requestID, raw)
	}

	// The outputs written in JSON are converted as ever, to raw contents:
	// the protocol has all the outputs of an answer raw, or none.
	converted, err := t.converter.convertRESTToGRPCResponse(&written, requestID, true)
	if err != nil {
		return nil, err
	}
	fromJSON := 0
	outputs := make([]*pb.ModelInferResponse_InferOutputTensor, len(answer.Outputs))
	contents := make([][]byte, len(answer.Outputs))
	for index, output := range answer.Outputs {
		packed, isBinary := binaryOutputs[index]
		if !isBinary {
			outputs[index], contents[index] = converted.Outputs[fromJSON], converted.RawOutputContents[fromJSON]
			fromJSON++
			continue
		}
		parameters := map[string]any{}
		for name, value := range output.Parameters {
			if name != binarySize {
				parameters[name] = value
			}
		}
		outputs[index] = &pb.ModelInferResponse_InferOutputTensor{
			Name: output.Name, Datatype: output.Datatype, Shape: output.Shape, Parameters: mapToGRPCParameters(parameters),
		}
		contents[index] = packed
	}
	converted.Outputs, converted.RawOutputContents = outputs, contents
	if raw {
		return converted, nil
	}
	// typed contents for a client that sent typed contents, where every
	// datatype of the answer has them
	for _, output := range outputs {
		if datatype, err := lookupDatatype(output.Datatype); err != nil || datatype.needsRaw() {
			return converted, nil
		}
	}
	for index, output := range outputs {
		if output.Contents, err = rawToContents(output.Datatype, contents[index]); err != nil {
			return nil, fmt.Errorf("output %q: %w", output.Name, err)
		}
	}
	converted.RawOutputContents = nil
	return converted, nil
}

// binarySizeOf reads binary_data_size from the parameters of an output.
func binarySizeOf(parameters map[string]any) (size int, isBinary bool, err error) {
	value, has := parameters[binarySize]
	if !has {
		return 0, false, nil
	}
	switch number := value.(type) {
	case json.Number:
		parsed, err := strconv.Atoi(number.String())
		if err != nil || parsed < 0 {
			return 0, true, fmt.Errorf("%s is %s", binarySize, number)
		}
		return parsed, true, nil
	case float64:
		if number < 0 || number != float64(int(number)) {
			return 0, true, fmt.Errorf("%s is %v", binarySize, number)
		}
		return int(number), true, nil
	}
	return 0, true, fmt.Errorf("%s is not a number", binarySize)
}
