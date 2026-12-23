package openinference

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
	pb "github.com/scc-digitalhub/digitalhub-serverless/pkg/proto/inference/v2"
)

// recoveringPipeline fails the next call with nextError, before it reaches
// the workload, then lets calls through: a gateway that had no capacity.
type recoveringPipeline struct {
	directPipeline
	nextError error
}

func (p *recoveringPipeline) Invoke(ctx context.Context, call pipeline.Call, ev *core.Event) (*core.Response, error) {
	if err := p.nextError; err != nil {
		p.nextError = nil
		return nil, err
	}
	return p.directPipeline.Invoke(ctx, call, ev)
}

type recoveryRuntime struct {
	calls int
}

func (r *recoveryRuntime) Invoke(context.Context, *core.Event) (*core.Response, error) {
	r.calls++
	return &core.Response{
		StatusCode: http.StatusOK,
		Body:       []byte(`{"outputs":[{"name":"output","datatype":"FP32","shape":[1],"data":[42]}]}`),
	}, nil
}
func (r *recoveryRuntime) Ready(context.Context) error { return nil }
func (r *recoveryRuntime) Close(context.Context) error { return nil }

func TestGatewayErrorsAndRecovery(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		httpCode int
		grpcCode codes.Code
	}{
		{"busy", core.ErrBusy, http.StatusServiceUnavailable, codes.ResourceExhausted},
		{"busy, wrapped", fmt.Errorf("pool: %w", core.ErrBusy), http.StatusServiceUnavailable, codes.ResourceExhausted},
		{"same message different error", errors.New(core.ErrBusy.Error()), http.StatusInternalServerError, codes.Unknown},
		{"unrelated failure", errors.New("call failed"), http.StatusInternalServerError, codes.Unknown},
		{"explicit internal status", status.Error(codes.Internal, "call failed"), http.StatusInternalServerError, codes.Internal},
		{"workload gone", core.ErrUpstream, http.StatusBadGateway, codes.Unavailable},
		{"timeout", core.ErrTimeout, http.StatusGatewayTimeout, codes.DeadlineExceeded},
		{"shutting down", core.ErrShutdown, http.StatusServiceUnavailable, codes.Unavailable},
	} {
		for _, protocol := range []string{"REST", "gRPC"} {
			t.Run(tc.name+"/"+protocol, func(t *testing.T) {
				oi := createTestOpenInferenceTrigger(t)
				r := &recoveryRuntime{}
				oi.workload = r
				oi.pipeline = &recoveringPipeline{directPipeline: directPipeline{workload: r}, nextError: tc.err}
				var err error

				if protocol == "REST" {
					mux := http.NewServeMux()
					oi.registerRESTHandlers(mux)
					infer := func() *httptest.ResponseRecorder {
						request := httptest.NewRequest(http.MethodPost, "/v2/models/test-model/infer", strings.NewReader(
							`{"inputs":[{"name":"input","datatype":"FP32","shape":[1],"data":[1]}]}`))
						response := httptest.NewRecorder()
						mux.ServeHTTP(response, request)
						return response
					}
					require.Equal(t, tc.httpCode, infer().Code)
					require.Zero(t, r.calls, "a rejected call must not reach the workload")
					response := infer()
					require.Equal(t, http.StatusOK, response.Code)
					var decoded RESTInferenceResponse
					require.NoError(t, json.Unmarshal(response.Body.Bytes(), &decoded))
					require.Len(t, decoded.Outputs, 1)
					require.Equal(t, []any{float64(42)}, decoded.Outputs[0].Data)
				} else {
					server := &grpcInferenceServer{trigger: oi}
					request := &pb.ModelInferRequest{
						ModelName: "test-model",
						Inputs: []*pb.ModelInferRequest_InferInputTensor{{
							Name: "input", Datatype: "FP32", Shape: []int64{1},
							Contents: &pb.InferTensorContents{Fp32Contents: []float32{1}},
						}},
					}
					_, err = server.ModelInfer(context.Background(), request)
					require.Equal(t, tc.grpcCode, status.Code(err))
					require.Zero(t, r.calls, "a rejected call must not reach the workload")
					response, err := server.ModelInfer(context.Background(), request)
					require.NoError(t, err)
					require.Len(t, response.Outputs, 1)
					require.Equal(t, []float32{42}, response.Outputs[0].Contents.Fp32Contents)
				}
				require.Equal(t, 1, r.calls, "the next request must be served once there is capacity again")
			})
		}
	}
}
