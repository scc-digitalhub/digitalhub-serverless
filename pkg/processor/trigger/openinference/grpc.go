/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0

OpenInference Protocol v2 gRPC implementation based on:
https://github.com/kserve/open-inference-protocol/blob/main/specification/protocol/inference_grpc.md
*/

package openinference

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/nuclio/nuclio-sdk-go"
	pb "github.com/scc-digitalhub/digitalhub-serverless/pkg/proto/inference/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// grpcInferenceServer implements the GRPCInferenceService
type grpcInferenceServer struct {
	pb.UnimplementedGRPCInferenceServiceServer
	trigger *openInference
}

// Register gRPC handlers
func (oi *openInference) registerGRPCHandlers(server *grpc.Server) {
	grpcServer := &grpcInferenceServer{
		trigger: oi,
	}
	pb.RegisterGRPCInferenceServiceServer(server, grpcServer)
	oi.Logger.InfoWith("gRPC handlers registered")
}

// ServerLive - Check liveness of the inference server
func (s *grpcInferenceServer) ServerLive(ctx context.Context, req *pb.ServerLiveRequest) (*pb.ServerLiveResponse, error) {
	return &pb.ServerLiveResponse{
		Live: true,
	}, nil
}

// ServerReady - Check readiness of the inference server
func (s *grpcInferenceServer) ServerReady(ctx context.Context, req *pb.ServerReadyRequest) (*pb.ServerReadyResponse, error) {
	return &pb.ServerReadyResponse{
		Ready: true,
	}, nil
}

// ModelReady - Check if a model is ready
func (s *grpcInferenceServer) ModelReady(ctx context.Context, req *pb.ModelReadyRequest) (*pb.ModelReadyResponse, error) {
	// Check if the requested model matches our configuration
	ready := req.Name == s.trigger.configuration.ModelName
	if req.Version != "" {
		ready = ready && req.Version == s.trigger.configuration.ModelVersion
	}

	return &pb.ModelReadyResponse{
		Ready: ready,
	}, nil
}

// ServerMetadata - Get server metadata
func (s *grpcInferenceServer) ServerMetadata(ctx context.Context, req *pb.ServerMetadataRequest) (*pb.ServerMetadataResponse, error) {
	return &pb.ServerMetadataResponse{
		Name:       "digitalhub-serverless",
		Version:    "1.0.0",
		Extensions: []string{},
	}, nil
}

// ModelMetadata - Get model metadata
func (s *grpcInferenceServer) ModelMetadata(ctx context.Context, req *pb.ModelMetadataRequest) (*pb.ModelMetadataResponse, error) {
	if req.Name != s.trigger.configuration.ModelName {
		return nil, status.Errorf(codes.NotFound, "model '%s' not found", req.Name)
	}
	// Same source as REST: the model's own signature when the runtime reports it.
	// The v2 proto generated here has no `parameters` field on TensorMetadata, so
	// quantization params stay REST-only for now
	inputTensors, outputTensors := s.trigger.modelTensors()

	// Convert input tensor definitions to metadata
	inputs := make([]*pb.TensorMetadata, len(inputTensors))
	for i, tensor := range inputTensors {
		inputs[i] = &pb.TensorMetadata{
			Name:     tensor.Name,
			Datatype: tensor.DataType,
			Shape:    tensor.Shape,
		}
	}

	// Convert output tensor definitions to metadata
	outputs := make([]*pb.TensorMetadata, len(outputTensors))
	for i, tensor := range outputTensors {
		outputs[i] = &pb.TensorMetadata{
			Name:     tensor.Name,
			Datatype: tensor.DataType,
			Shape:    tensor.Shape,
		}
	}

	return &pb.ModelMetadataResponse{
		Name:     s.trigger.configuration.ModelName,
		Versions: []string{s.trigger.configuration.ModelVersion},
		Platform: s.trigger.configuration.RuntimeConfiguration.Spec.Runtime,
		Inputs:   inputs,
		Outputs:  outputs,
	}, nil
}

// ModelInfer - Perform inference using a specific model
func (s *grpcInferenceServer) ModelInfer(ctx context.Context, req *pb.ModelInferRequest) (*pb.ModelInferResponse, error) {
	// Validate the requested model name (mirrors ModelReady and the REST path).
	if req.ModelName != s.trigger.configuration.ModelName {
		return nil, status.Errorf(codes.NotFound, "model '%s' not found", req.ModelName)
	}
	// Convert gRPC request to REST format for processing
	restRequest, err := s.convertGRPCToRESTRequest(req)
	if err != nil {
		s.trigger.Logger.WarnWith("Invalid inference request", "error", err)
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	// Marshal to JSON for the event body
	body, err := Serialize(restRequest)
	if err != nil {
		s.trigger.Logger.WarnWith("Failed to marshal request", "error", err)
		return nil, status.Errorf(codes.InvalidArgument, "invalid tensor values: %v", err)
	}

	// Create nuclio event
	event := &Event{
		body: body,
		headers: withTraceHeaders(map[string]any{
			"X-Model-Name":    s.trigger.configuration.ModelName,
			"X-Model-Version": s.trigger.configuration.ModelVersion,
			"X-Request-ID":    req.Id,
			"X-Protocol":      "grpc",
		}, grpcTraceHeaders(ctx)),
		timestamp:    time.Now(),
		modelName:    req.ModelName,
		modelVersion: s.trigger.configuration.ModelVersion,
		parameters:   grpcParametersToMap(req.Parameters),
	}

	// Submit to worker
	// Worker-ALLOCATION timeout (see rest.go): queue up to 60s for a free worker.
	response, submitError, processError := s.trigger.AllocateWorkerAndSubmitEvent(
		event,
		s.trigger.Logger,
		60*time.Second,
	)

	if submitError != nil {
		s.trigger.Logger.WarnWith("Failed to submit event", "error", submitError)
		return nil, inferenceGRPCError(submitError)
	}

	if processError != nil {
		s.trigger.Logger.WarnWith("Failed to process event", "error", processError)
		return nil, inferenceGRPCError(processError)
	}

	// Convert response to gRPC format
	switch typedResponse := response.(type) {
	case nuclio.Response:
		// An error status is the function's error, not an inference response.
		if code, message, failed := functionError(typedResponse); failed {
			return nil, status.Error(grpcCodeFromHTTP(code), message)
		}

		restResponse, err := Deserialize(typedResponse.Body)
		if err != nil {
			s.trigger.Logger.WarnWith("Failed to parse function response", "error", err)
			return nil, status.Errorf(codes.Internal, "invalid function response: %v", err)
		}

		// Answer raw when the client sent raw, as Triton and KServe do: clients
		// such as tritonclient read outputs from raw_output_contents.
		grpcResponse, err := s.convertRESTToGRPCResponse(restResponse, req.Id, len(req.RawInputContents) > 0)
		if err != nil {
			s.trigger.Logger.WarnWith("Invalid function response", "error", err)
			return nil, status.Errorf(codes.Internal, "invalid function response: %v", err)
		}
		return grpcResponse, nil

	default:
		s.trigger.Logger.WarnWith("Unexpected response type", "type", fmt.Sprintf("%T", response))
		return nil, status.Errorf(codes.Internal, "unexpected function response type %T", response)
	}
}

// grpcParametersToMap converts protocol parameters to their JSON values.
func grpcParametersToMap(params map[string]*pb.InferParameter) map[string]any {
	result := make(map[string]any, len(params))
	for key, param := range params {
		switch p := param.GetParameterChoice().(type) {
		case *pb.InferParameter_BoolParam:
			result[key] = p.BoolParam
		case *pb.InferParameter_Int64Param:
			result[key] = p.Int64Param
		case *pb.InferParameter_StringParam:
			result[key] = p.StringParam
		case *pb.InferParameter_DoubleParam:
			result[key] = p.DoubleParam
		case *pb.InferParameter_Uint64Param:
			result[key] = p.Uint64Param
		}
	}
	return result
}

// mapToGRPCParameters converts the function's JSON parameters to protocol ones:
// integers to int64 (uint64 beyond its range), other numbers to double. Values the
// protocol cannot type (arrays, objects) are passed as their JSON text; nulls are
// dropped.
func mapToGRPCParameters(params map[string]any) map[string]*pb.InferParameter {
	result := make(map[string]*pb.InferParameter, len(params))
	for key, value := range params {
		if param := toGRPCParameter(value); param != nil {
			result[key] = param
		}
	}
	return result
}

func toGRPCParameter(value any) *pb.InferParameter {
	int64Param := func(n int64) *pb.InferParameter {
		return &pb.InferParameter{ParameterChoice: &pb.InferParameter_Int64Param{Int64Param: n}}
	}
	uint64Param := func(n uint64) *pb.InferParameter {
		if n <= math.MaxInt64 {
			return int64Param(int64(n))
		}
		return &pb.InferParameter{ParameterChoice: &pb.InferParameter_Uint64Param{Uint64Param: n}}
	}
	doubleParam := func(f float64) *pb.InferParameter {
		return &pb.InferParameter{ParameterChoice: &pb.InferParameter_DoubleParam{DoubleParam: f}}
	}
	stringParam := func(s string) *pb.InferParameter {
		return &pb.InferParameter{ParameterChoice: &pb.InferParameter_StringParam{StringParam: s}}
	}

	switch v := value.(type) {
	case nil:
		return nil
	case bool:
		return &pb.InferParameter{ParameterChoice: &pb.InferParameter_BoolParam{BoolParam: v}}
	case string:
		return stringParam(v)
	case json.Number:
		if n, err := strconv.ParseInt(string(v), 10, 64); err == nil {
			return int64Param(n)
		}
		if n, err := strconv.ParseUint(string(v), 10, 64); err == nil {
			return uint64Param(n)
		}
		if f, err := v.Float64(); err == nil {
			return doubleParam(f)
		}
		return stringParam(string(v))
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return int64Param(reflected.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return uint64Param(reflected.Uint())
	case reflect.Float32, reflect.Float64:
		return doubleParam(reflected.Float())
	}
	if encoded, err := json.Marshal(value); err == nil {
		return stringParam(string(encoded))
	}
	return stringParam(fmt.Sprint(value))
}

// Helper to convert gRPC request to REST request
func (s *grpcInferenceServer) convertGRPCToRESTRequest(req *pb.ModelInferRequest) (*RESTInferenceRequest, error) {
	if len(req.RawInputContents) != 0 && len(req.RawInputContents) != len(req.Inputs) {
		return nil, fmt.Errorf("raw_input_contents must contain one entry per input")
	}
	restReq := &RESTInferenceRequest{
		ID:         req.Id,
		Parameters: grpcParametersToMap(req.Parameters),
		Inputs:     make([]RESTInferInputTensor, len(req.Inputs)),
		Outputs:    make([]RESTInferOutputTensor, len(req.Outputs)),
	}

	// Convert input tensors. BYTES data stays [][]byte here: Serialize renders it
	// as strings for the function.
	for i, input := range req.Inputs {
		data, err := s.convertTensorContents(input.Contents, req.RawInputContents, i, input.Datatype, input.Shape)
		if err != nil {
			return nil, fmt.Errorf("input[%d]: %w", i, err)
		}
		shape := input.Shape
		if shape == nil {
			// An empty repeated field decodes as nil: keep a scalar's shape [] rather than null.
			shape = []int64{}
		}
		restReq.Inputs[i] = RESTInferInputTensor{
			Name:       input.Name,
			Shape:      shape,
			Datatype:   input.Datatype,
			Parameters: grpcParametersToMap(input.Parameters),
			Data:       data,
		}
	}

	// Convert requested outputs
	for i, output := range req.Outputs {
		restReq.Outputs[i] = RESTInferOutputTensor{
			Name:       output.Name,
			Parameters: grpcParametersToMap(output.Parameters),
		}
	}

	return restReq, nil
}

// convertRESTToGRPCResponse converts the function's response. Every output is
// validated against its datatype and shape first, so a malformed response fails
// instead of reaching the client as wrong values. Outputs go in
// raw_output_contents when raw is set or when a datatype has no typed contents
// field (FP16, BF16); the protocol then requires raw for every output.
func (s *grpcInferenceServer) convertRESTToGRPCResponse(resp *RESTInferenceResponse, requestID string, raw bool) (*pb.ModelInferResponse, error) {
	grpcResp := &pb.ModelInferResponse{
		ModelName:    resp.ModelName,
		ModelVersion: resp.ModelVersion,
		Id:           resp.ID,
		Parameters:   mapToGRPCParameters(resp.Parameters),
		Outputs:      make([]*pb.ModelInferResponse_InferOutputTensor, len(resp.Outputs)),
	}

	if grpcResp.ModelName == "" {
		grpcResp.ModelName = s.trigger.configuration.ModelName
	}
	if grpcResp.ModelVersion == "" {
		grpcResp.ModelVersion = s.trigger.configuration.ModelVersion
	}
	if grpcResp.Id == "" {
		grpcResp.Id = requestID
	}

	values := make([]*tensorValues, len(resp.Outputs))
	for i := range resp.Outputs {
		output := &resp.Outputs[i]
		parsed, err := checkOutputTensor(output, true)
		if err != nil {
			return nil, fmt.Errorf("output %q: %w", output.Name, err)
		}
		values[i] = parsed
		raw = raw || parsed.datatype.needsRaw()
	}

	for i, output := range resp.Outputs {
		tensor := &pb.ModelInferResponse_InferOutputTensor{
			Name:       output.Name,
			Datatype:   output.Datatype,
			Shape:      output.Shape,
			Parameters: mapToGRPCParameters(output.Parameters),
		}
		// gRPC carries the decoded bytes: the base64 marker no longer applies.
		if output.Datatype == "BYTES" && isBase64Bytes(output.Parameters) {
			delete(tensor.Parameters, ContentTypeParameter)
		}
		if raw {
			grpcResp.RawOutputContents = append(grpcResp.RawOutputContents, values[i].raw())
		} else {
			tensor.Contents = values[i].contents()
		}
		grpcResp.Outputs[i] = tensor
	}

	return grpcResp, nil
}

// Helper to convert tensor contents from protobuf to generic data
func (s *grpcInferenceServer) convertTensorContents(contents *pb.InferTensorContents, rawInputContents [][]byte, index int, datatype string, shape []int64) (any, error) {
	if contents != nil && len(rawInputContents) != 0 {
		return nil, fmt.Errorf("contents and raw_input_contents are mutually exclusive")
	}
	dt, err := lookupDatatype(datatype)
	if err != nil {
		return nil, err
	}

	var data any
	if contents != nil {
		switch dt.name {
		case "BOOL":
			data, err = validatedTensorContents(contents, contents.BoolContents, datatype)
		case "INT8", "INT16", "INT32":
			var values []int32
			if values, err = validatedTensorContents(contents, contents.IntContents, datatype); err == nil {
				err = checkIntRange(values, dt)
			}
			data = values
		case "INT64":
			data, err = validatedTensorContents(contents, contents.Int64Contents, datatype)
		case "UINT8", "UINT16", "UINT32":
			var values []uint32
			if values, err = validatedTensorContents(contents, contents.UintContents, datatype); err == nil {
				err = checkIntRange(values, dt)
			}
			data = values
		case "UINT64":
			data, err = validatedTensorContents(contents, contents.Uint64Contents, datatype)
		case "FP32":
			data, err = validatedTensorContents(contents, contents.Fp32Contents, datatype)
		case "FP64":
			data, err = validatedTensorContents(contents, contents.Fp64Contents, datatype)
		case "BYTES":
			data, err = validatedTensorContents(contents, contents.BytesContents, datatype)
		default:
			return nil, fmt.Errorf("unsupported datatype %q in contents: %s tensors must use raw_input_contents", datatype, datatype)
		}
	} else if index >= 0 && index < len(rawInputContents) {
		data, err = BytesToTensor(dt.name, rawInputContents[index], shape)
	} else {
		return nil, fmt.Errorf("no contents and no raw_input_contents")
	}
	if err != nil {
		return nil, err
	}

	if err := checkElementCount(shape, reflect.ValueOf(data).Len()); err != nil {
		return nil, err
	}
	return data, nil
}

func validatedTensorContents[T any](contents *pb.InferTensorContents, selected []T, datatype string) ([]T, error) {
	count := len(contents.BoolContents) + len(contents.IntContents) + len(contents.Int64Contents) +
		len(contents.UintContents) + len(contents.Uint64Contents) + len(contents.Fp32Contents) +
		len(contents.Fp64Contents) + len(contents.BytesContents)
	if count != len(selected) {
		return nil, fmt.Errorf("contents do not match datatype %q", datatype)
	}
	// Empty repeated protobuf fields decode as nil; preserve an empty tensor as
	// JSON [] rather than null, matching the raw tensor representation.
	if selected == nil {
		return []T{}, nil
	}
	return selected, nil
}

// BytesToTensor decodes one raw_input_contents entry (little-endian, row-major).
// The element count is checked against the shape by the caller.
func BytesToTensor(dataType string, data []byte, shape []int64) (any, error) {
	// Normalize data type to uppercase
	dataType = strings.ToUpper(dataType)

	switch dataType {
	case "BOOL":
		result := make([]bool, len(data))
		for i, b := range data {
			result[i] = b != 0
		}
		return result, nil
	case "BYTES":
		// Each element is a 4-byte little-endian length followed by its bytes.
		return splitRawBytes(data)

	case "UINT8":
		// Convert to []int to avoid base64 encoding in JSON
		result := make([]int, len(data))
		for i, b := range data {
			result[i] = int(b)
		}
		return result, nil

	case "INT8":
		result := make([]int, len(data))
		for i, b := range data {
			result[i] = int(int8(b))
		}
		return result, nil

	case "UINT16":
		if len(data)%2 != 0 {
			return nil, fmt.Errorf("tensor: data length %d is not a multiple of 2 for UINT16", len(data))
		}
		result := make([]uint16, len(data)/2)
		for i := range result {
			result[i] = binary.LittleEndian.Uint16(data[i*2 : i*2+2])
		}
		return result, nil

	case "INT16":
		if len(data)%2 != 0 {
			return nil, fmt.Errorf("tensor: data length %d is not a multiple of 2 for INT16", len(data))
		}
		result := make([]int16, len(data)/2)
		for i := range result {
			result[i] = int16(binary.LittleEndian.Uint16(data[i*2 : i*2+2]))
		}
		return result, nil

	case "UINT32":
		if len(data)%4 != 0 {
			return nil, fmt.Errorf("tensor: data length %d is not a multiple of 4 for UINT32", len(data))
		}
		result := make([]uint32, len(data)/4)
		for i := range result {
			result[i] = binary.LittleEndian.Uint32(data[i*4 : i*4+4])
		}
		return result, nil

	case "INT32":
		if len(data)%4 != 0 {
			return nil, fmt.Errorf("tensor: data length %d is not a multiple of 4 for INT32", len(data))
		}
		result := make([]int32, len(data)/4)
		for i := range result {
			result[i] = int32(binary.LittleEndian.Uint32(data[i*4 : i*4+4]))
		}
		return result, nil

	case "UINT64":
		if len(data)%8 != 0 {
			return nil, fmt.Errorf("tensor: data length %d is not a multiple of 8 for UINT64", len(data))
		}
		result := make([]uint64, len(data)/8)
		for i := range result {
			result[i] = binary.LittleEndian.Uint64(data[i*8 : i*8+8])
		}
		return result, nil

	case "INT64":
		if len(data)%8 != 0 {
			return nil, fmt.Errorf("tensor: data length %d is not a multiple of 8 for INT64", len(data))
		}
		result := make([]int64, len(data)/8)
		for i := range result {
			result[i] = int64(binary.LittleEndian.Uint64(data[i*8 : i*8+8]))
		}
		return result, nil

	case "FP16":
		// FP16 (half precision) - convert to float32 for JSON representation
		if len(data)%2 != 0 {
			return nil, fmt.Errorf("tensor: data length %d is not a multiple of 2 for FP16", len(data))
		}
		result := make([]float32, len(data)/2)
		for i := range result {
			bits := binary.LittleEndian.Uint16(data[i*2 : i*2+2])
			result[i] = float16ToFloat32(bits)
		}
		return result, nil

	case "BF16":
		// BF16 - the upper half of an FP32, widened to float32 for JSON
		if len(data)%2 != 0 {
			return nil, fmt.Errorf("tensor: data length %d is not a multiple of 2 for BF16", len(data))
		}
		result := make([]float32, len(data)/2)
		for i := range result {
			result[i] = bfloat16ToFloat32(binary.LittleEndian.Uint16(data[i*2 : i*2+2]))
		}
		return result, nil

	case "FP32":
		if len(data)%4 != 0 {
			return nil, fmt.Errorf("tensor: data length %d is not a multiple of 4 for FP32", len(data))
		}
		result := make([]float32, len(data)/4)
		for i := range result {
			bits := binary.LittleEndian.Uint32(data[i*4 : i*4+4])
			result[i] = math.Float32frombits(bits)
		}
		return result, nil

	case "FP64":
		if len(data)%8 != 0 {
			return nil, fmt.Errorf("tensor: data length %d is not a multiple of 8 for FP64", len(data))
		}
		result := make([]float64, len(data)/8)
		for i := range result {
			bits := binary.LittleEndian.Uint64(data[i*8 : i*8+8])
			result[i] = math.Float64frombits(bits)
		}
		return result, nil

	default:
		return nil, fmt.Errorf("tensor: unsupported data type '%s'. Supported types: BOOL, UINT8, INT8, UINT16, INT16, UINT32, INT32, UINT64, INT64, FP16, BF16, FP32, FP64, BYTES", dataType)
	}
}

func float16ToFloat32(bits uint16) float32 {
	// Extract sign, exponent, and mantissa
	sign := uint32(bits&0x8000) << 16
	exponent := uint32(bits&0x7C00) >> 10
	mantissa := uint32(bits & 0x03FF)

	var result uint32
	if exponent == 0 {
		if mantissa == 0 {
			// Zero
			result = sign
		} else {
			// Denormalized number
			exponent = 1
			for (mantissa & 0x400) == 0 {
				mantissa <<= 1
				exponent--
			}
			mantissa &= 0x3FF
			result = sign | ((exponent + 112) << 23) | (mantissa << 13)
		}
	} else if exponent == 0x1F {
		// Infinity or NaN
		result = sign | 0x7F800000 | (mantissa << 13)
	} else {
		// Normalized number
		result = sign | ((exponent + 112) << 23) | (mantissa << 13)
	}

	return math.Float32frombits(result)
}
