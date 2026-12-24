// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package openinference

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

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
// itself. The conversion of tensors is the one of the event path.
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

// request sends one REST request to the workload, through the pipeline, and
// returns its status and body. The error is a failure of the gateway, as a
// gRPC status, with the trailer that says so.
func (t *translator) request(ctx context.Context, operation, method, path string, body []byte, model, version string) (int, []byte, error) {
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
	var (
		statusCode int
		answer     []byte
		received   *pipeline.Capture
	)
	// the request and the answer in their JSON form, when content is captured
	if capturer, can := t.pipeline.(pipeline.ContentCapturer); can {
		sent := capturer.CaptureBody(pipeline.RequestBody, "application/json", "")
		if sent != nil && len(body) > 0 {
			sent.Write(body)
		}
		received = capturer.CaptureBody(pipeline.ResponseBody, "application/json", "")
		call.RequestObserver, call.ResponseObserver = pipeline.Observers(sent), pipeline.Observers(received)
	}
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
			outgoing.Header.Set("Content-Type", "application/json")
		}
		response, err := t.client.Do(outgoing)
		if err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			return 0, fmt.Errorf("%w: %v", core.ErrUpstream, err)
		}
		defer response.Body.Close()
		statusCode = response.StatusCode
		if answer, err = io.ReadAll(io.LimitReader(response.Body, maxCheckedBody)); err != nil {
			return statusCode, fmt.Errorf("%w: %v", core.ErrUpstream, err)
		}
		if received != nil {
			received.Write(answer)
		}
		return statusCode, nil
	})
	if err != nil {
		if reason := core.Reason(err); reason != "" {
			grpc.SetTrailer(ctx, metadata.Pairs(strings.ToLower(core.GatewayErrorHeader), reason)) // nolint: errcheck
		}
		if ctx.Err() != nil {
			return 0, nil, status.FromContextError(ctx.Err()).Err()
		}
		return 0, nil, inferenceGRPCError(err)
	}
	return statusCode, answer, nil
}

// failed returns the gRPC status of an answer of the workload that is an
// error, with its message, or nil.
func failed(statusCode int, body []byte) error {
	if code, message, isError := functionError(&core.Response{StatusCode: statusCode, Body: body}); isError {
		return status.Error(grpcCodeFromHTTP(code), message)
	}
	return nil
}

// flag reads a boolean field of an answer, which servers write as
// {"live": true} or leave out, the status saying it all.
func flag(body []byte, name string, fallback bool) bool {
	var fields map[string]any
	if json.Unmarshal(body, &fields) == nil {
		if value, isBool := fields[name].(bool); isBool {
			return value
		}
	}
	return fallback
}

// ServerLive asks GET /v2/health/live.
func (t *translator) ServerLive(ctx context.Context, _ *pb.ServerLiveRequest) (*pb.ServerLiveResponse, error) {
	statusCode, body, err := t.request(ctx, "inference.GRPCInferenceService/ServerLive", http.MethodGet, "/v2/health/live", nil, "", "")
	if err != nil {
		return nil, err
	}
	return &pb.ServerLiveResponse{Live: statusCode < 300 && flag(body, "live", true)}, nil
}

// ServerReady asks GET /v2/health/ready.
func (t *translator) ServerReady(ctx context.Context, _ *pb.ServerReadyRequest) (*pb.ServerReadyResponse, error) {
	statusCode, body, err := t.request(ctx, "inference.GRPCInferenceService/ServerReady", http.MethodGet, "/v2/health/ready", nil, "", "")
	if err != nil {
		return nil, err
	}
	return &pb.ServerReadyResponse{Ready: statusCode < 300 && flag(body, "ready", true)}, nil
}

// ModelReady asks GET /v2/models/{name}/ready.
func (t *translator) ModelReady(ctx context.Context, req *pb.ModelReadyRequest) (*pb.ModelReadyResponse, error) {
	statusCode, body, err := t.request(ctx, "inference.GRPCInferenceService/ModelReady", http.MethodGet,
		modelPath(req.GetName(), req.GetVersion())+"/ready", nil, req.GetName(), req.GetVersion())
	if err != nil {
		return nil, err
	}
	return &pb.ModelReadyResponse{Ready: statusCode < 300 && flag(body, "ready", true)}, nil
}

// ServerMetadata asks GET /v2.
func (t *translator) ServerMetadata(ctx context.Context, _ *pb.ServerMetadataRequest) (*pb.ServerMetadataResponse, error) {
	statusCode, body, err := t.request(ctx, "inference.GRPCInferenceService/ServerMetadata", http.MethodGet, "/v2", nil, "", "")
	if err != nil {
		return nil, err
	}
	if err := failed(statusCode, body); err != nil {
		return nil, err
	}
	var answer ServerMetadataResponse
	if err := json.Unmarshal(body, &answer); err != nil {
		return nil, status.Errorf(codes.Internal, "invalid answer of the workload: %v", err)
	}
	return &pb.ServerMetadataResponse{Name: answer.Name, Version: answer.Version, Extensions: answer.Extensions}, nil
}

// ModelMetadata asks GET /v2/models/{name}.
func (t *translator) ModelMetadata(ctx context.Context, req *pb.ModelMetadataRequest) (*pb.ModelMetadataResponse, error) {
	statusCode, body, err := t.request(ctx, "inference.GRPCInferenceService/ModelMetadata", http.MethodGet,
		modelPath(req.GetName(), req.GetVersion()), nil, req.GetName(), req.GetVersion())
	if err != nil {
		return nil, err
	}
	if err := failed(statusCode, body); err != nil {
		return nil, err
	}
	var answer ModelMetadataResponse
	if err := json.Unmarshal(body, &answer); err != nil {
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
		Name: answer.Name, Versions: answer.Versions, Platform: answer.Platform,
		Inputs: tensors(answer.Inputs), Outputs: tensors(answer.Outputs),
	}, nil
}

// ModelInfer asks POST /v2/models/{name}/infer with the request in the JSON
// form of the protocol, and turns the answer back.
func (t *translator) ModelInfer(ctx context.Context, req *pb.ModelInferRequest) (*pb.ModelInferResponse, error) {
	restRequest, err := t.converter.convertGRPCToRESTRequest(req)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	body, err := Serialize(restRequest)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid tensor values: %v", err)
	}
	statusCode, answer, err := t.request(ctx, "inference.GRPCInferenceService/ModelInfer", http.MethodPost,
		modelPath(req.GetModelName(), req.GetModelVersion())+"/infer", body, req.GetModelName(), req.GetModelVersion())
	if err != nil {
		return nil, err
	}
	if err := failed(statusCode, answer); err != nil {
		return nil, err
	}
	restResponse, err := Deserialize(answer)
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
	grpcResponse, err := t.converter.convertRESTToGRPCResponse(restResponse, req.GetId(), len(req.GetRawInputContents()) > 0)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "invalid answer of the workload: %v", err)
	}
	return grpcResponse, nil
}
