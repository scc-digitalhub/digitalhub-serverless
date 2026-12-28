/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/

package openinference

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
)

// testConfiguration is the configuration of the interface under test, as the
// configuration file gives it.
const testConfiguration = `{
	"kind": "openinference", "name": "test",
	"model_name": "test-model", "model_version": "1.0",
	"rest_port": 8080, "grpc_port": 9000, "enable_rest": true, "enable_grpc": true,
	"input_tensors": [{"name": "input", "datatype": "FP32", "shape": [1, 3]}],
	"output_tensors": [{"name": "output", "datatype": "FP32", "shape": [1, 1]}]
}`

func createTestOpenInferenceTrigger(t *testing.T) *openInference {
	config, err := NewConfiguration(func(target any) error {
		return json.Unmarshal([]byte(testConfiguration), target)
	})
	assert.NoError(t, err)
	oi, err := New(Options{Configuration: config, Pipeline: directPipeline{}, Platform: "python"})
	assert.NoError(t, err)
	return oi
}

// setWorkload makes the interface under test call the workload, through a
// pipeline that adds nothing.
func (oi *openInference) setWorkload(workload core.Workload) {
	oi.workload = workload
	oi.pipeline = directPipeline{workload: workload}
}

// directPipeline calls the workload without the common functions.
type directPipeline struct {
	workload core.Workload
}

func (p directPipeline) Invoke(ctx context.Context, _ pipeline.Call, ev *core.Event) (*core.Response, error) {
	return p.workload.Invoke(ctx, ev)
}

func (p directPipeline) TryInvoke(ctx context.Context, call pipeline.Call, ev *core.Event) (*core.Response, error) {
	return p.Invoke(ctx, call, ev)
}

func (p directPipeline) Stream(ctx context.Context, _ pipeline.Call, fn func(context.Context) (int, error)) error {
	_, err := fn(ctx)
	return err
}

// testWorkload is a workload whose answer to an event is given by a function.
type testWorkload struct {
	invoke func(ctx context.Context, ev *core.Event) (*core.Response, error)
}

func (w *testWorkload) Invoke(ctx context.Context, ev *core.Event) (*core.Response, error) {
	return w.invoke(ctx, ev)
}
func (w *testWorkload) Ready(context.Context) error { return nil }
func (w *testWorkload) Close(context.Context) error { return nil }

func TestRESTHandleServerLive(t *testing.T) {
	oi := createTestOpenInferenceTrigger(t)

	req := httptest.NewRequest("GET", "/v2/health/live", nil)
	w := httptest.NewRecorder()

	oi.handleServerLive(w, req)

	assert.Equal(t, http.StatusOK, w.Code)

	var response ServerLiveResponse
	err := json.Unmarshal(w.Body.Bytes(), &response)
	assert.NoError(t, err)
	assert.True(t, response.Live)
}

func TestRESTHandleServerReady(t *testing.T) {
	oi := createTestOpenInferenceTrigger(t)

	req := httptest.NewRequest("GET", "/v2/health/ready", nil)
	w := httptest.NewRecorder()

	oi.handleServerReady(w, req)

	assert.Equal(t, http.StatusOK, w.Code)

	var response ServerReadyResponse
	err := json.Unmarshal(w.Body.Bytes(), &response)
	assert.NoError(t, err)
	assert.True(t, response.Ready)
}

func TestRESTHandleModelMetadata(t *testing.T) {
	oi := createTestOpenInferenceTrigger(t)

	req := httptest.NewRequest("GET", "/v2/models/test-model", nil)
	w := httptest.NewRecorder()

	oi.handleModelMetadata(w, req)

	assert.Equal(t, http.StatusOK, w.Code)

	var response ModelMetadataResponse
	err := json.Unmarshal(w.Body.Bytes(), &response)
	assert.NoError(t, err)
	assert.Equal(t, "test-model", response.Name)
	// Note: gRPC proto uses Versions (plural)
	assert.Len(t, response.Inputs, 1)
	assert.Equal(t, "input", response.Inputs[0].Name)
	assert.Equal(t, "FP32", response.Inputs[0].Datatype)
	assert.Equal(t, []int64{1, 3}, response.Inputs[0].Shape)
	assert.Len(t, response.Outputs, 1)
	assert.Equal(t, "output", response.Outputs[0].Name)
}

func TestRESTJSONSerialization(t *testing.T) {
	t.Run("InferenceInputTensor", func(t *testing.T) {
		tensor := RESTInferInputTensor{
			Name:     "input",
			Datatype: "FP32",
			Shape:    []int64{1, 3},
			Data:     []interface{}{1.0, 2.0, 3.0},
		}

		body, err := json.Marshal(tensor)
		assert.NoError(t, err)

		var decoded RESTInferInputTensor
		err = json.Unmarshal(body, &decoded)
		assert.NoError(t, err)
		assert.Equal(t, "input", decoded.Name)
		assert.Equal(t, []int64{1, 3}, decoded.Shape)
		assert.Len(t, decoded.Data, 3)
	})

	t.Run("ScalarAndRequestedOutput", func(t *testing.T) {
		scalar, err := json.Marshal(RESTInferOutputTensor{Name: "y", Shape: []int64{}, Datatype: "FP32", Data: []float32{1}})
		assert.NoError(t, err)
		assert.JSONEq(t, `{"name":"y","shape":[],"datatype":"FP32","data":[1]}`, string(scalar))
		requested, err := json.Marshal(RESTInferOutputTensor{Name: "y"})
		assert.NoError(t, err)
		assert.JSONEq(t, `{"name":"y"}`, string(requested))
	})

	t.Run("InferenceOutputTensor", func(t *testing.T) {
		tensor := RESTInferOutputTensor{
			Name:     "output",
			Datatype: "FP32",
			Shape:    []int64{1, 1},
			Data:     []interface{}{0.95},
		}

		body, err := json.Marshal(tensor)
		assert.NoError(t, err)

		var decoded RESTInferOutputTensor
		err = json.Unmarshal(body, &decoded)
		assert.NoError(t, err)
		assert.Equal(t, "output", decoded.Name)
	})
}

func TestTheRESTSideIsMeasured(t *testing.T) {
	config, err := NewConfiguration(func(target any) error { return json.Unmarshal([]byte(testConfiguration), target) })
	assert.NoError(t, err)
	reader := sdkmetric.NewManualReader()
	oi, err := New(Options{Configuration: config, Pipeline: directPipeline{}, MeterProvider: sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))})
	assert.NoError(t, err)
	handler := oi.newRESTServer().Handler
	for _, path := range []string{"/v2/models/any-name", "/nowhere/7"} {
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", path, nil))
	}
	var collected metricdata.ResourceMetrics
	assert.NoError(t, reader.Collect(context.Background(), &collected))
	routes := map[string]bool{}
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			if data, is := m.Data.(metricdata.Histogram[float64]); is && m.Name == "http.server.request.duration" {
				for _, point := range data.DataPoints {
					route, _ := point.Attributes.Value("http.route")
					routes[route.AsString()] = true
				}
			}
		}
	}
	assert.Equal(t, map[string]bool{"/v2/models/{model}": true, "": true}, routes)
}

// recordingPipeline keeps the calls it is given.
type recordingPipeline struct {
	directPipeline
	calls []pipeline.Call
}

func (p *recordingPipeline) Invoke(ctx context.Context, call pipeline.Call, ev *core.Event) (*core.Response, error) {
	p.calls = append(p.calls, call)
	return p.directPipeline.Invoke(ctx, call, ev)
}

func (p *recordingPipeline) Stream(ctx context.Context, call pipeline.Call, fn func(context.Context) (int, error)) error {
	p.calls = append(p.calls, call)
	return p.directPipeline.Stream(ctx, call, fn)
}

// An inference over REST, with a function and with a workload that takes
// tensors: how its span is named, and what is recorded when its client leaves.
func TestARESTInferenceIsNamedByItsRouteAndMayLoseItsClient(t *testing.T) {
	const body = `{"inputs":[{"name":"x","datatype":"FP32","shape":[1],"data":[1]}]}`
	ctx, leave := context.WithCancel(context.Background())
	leave()
	for name, workload := range map[string]core.Workload{
		"function": &testWorkload{invoke: func(ctx context.Context, _ *core.Event) (*core.Response, error) {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return &core.Response{StatusCode: 200, Body: []byte(`{"outputs":[]}`)}, nil
		}},
		"tensors": &tensorWorkload{t: t, infer: func(*core.InferRequest) (*core.InferResponse, error) {
			return nil, context.Canceled
		}},
	} {
		t.Run(name, func(t *testing.T) {
			reader := sdkmetric.NewManualReader()
			calls := &recordingPipeline{directPipeline: directPipeline{workload: workload}}
			configuration := createTestOpenInferenceTrigger(t).configuration
			oi, err := New(Options{Configuration: configuration, Workload: workload, Pipeline: calls,
				MeterProvider: sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))})
			assert.NoError(t, err)
			handler := oi.newRESTServer().Handler
			prefix := "/v2/models/" + configuration.ModelName
			for path, route := range map[string]string{
				prefix + "/infer":            "/v2/models/{model}/infer",
				prefix + "/versions/1/infer": "/v2/models/{model}/versions/{version}/infer",
			} {
				calls.calls = nil
				answer := httptest.NewRecorder()
				handler.ServeHTTP(answer, httptest.NewRequest("POST", path, strings.NewReader(body)).WithContext(ctx))
				assert.Zero(t, answer.Body.Len(), "nothing is written to a client that left")
				if assert.Len(t, calls.calls, 1) {
					assert.Equal(t, "POST "+route, calls.calls[0].Operation)
					assert.Contains(t, calls.calls[0].Attributes, attribute.String("http.route", route))
				}
			}
			var collected metricdata.ResourceMetrics
			assert.NoError(t, reader.Collect(context.Background(), &collected))
			series := 0
			for _, scope := range collected.ScopeMetrics {
				for _, m := range scope.Metrics {
					if data, is := m.Data.(metricdata.Histogram[float64]); is && m.Name == "http.server.request.duration" {
						for _, point := range data.DataPoints {
							code, _ := point.Attributes.Value("http.response.status_code")
							assert.Equal(t, int64(499), code.AsInt64())
							series++
						}
					}
				}
			}
			assert.Equal(t, 2, series)
		})
	}
}
