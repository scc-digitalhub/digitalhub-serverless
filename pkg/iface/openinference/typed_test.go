/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/

package openinference

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	pb "github.com/scc-digitalhub/digitalhub-serverless/pkg/proto/inference/v2"
)

// tensorWorkload takes typed tensors: it answers with the inputs, renamed,
// or as infer says. Events must not reach it.
type tensorWorkload struct {
	t       *testing.T
	infer   func(*core.InferRequest) (*core.InferResponse, error)
	request *core.InferRequest
}

func (w *tensorWorkload) Invoke(context.Context, *core.Event) (*core.Response, error) {
	w.t.Error("a workload that takes tensors must not be sent the JSON form of a request")
	return nil, errors.New("unexpected event")
}
func (w *tensorWorkload) Ready(context.Context) error { return nil }
func (w *tensorWorkload) Close(context.Context) error { return nil }

func (w *tensorWorkload) Infer(_ context.Context, request *core.InferRequest) (*core.InferResponse, error) {
	w.request = request
	if w.infer != nil {
		return w.infer(request)
	}
	response := &core.InferResponse{ID: request.ID}
	for _, input := range request.Inputs {
		response.Outputs = append(response.Outputs, core.Tensor{
			Name: "out_" + input.Name, Datatype: input.Datatype, Shape: input.Shape, Raw: input.Raw,
		})
	}
	return response, nil
}

func (w *tensorWorkload) ModelTensors() (inputs, outputs []core.TensorDef) {
	return []core.TensorDef{{Name: "x", Datatype: "FP32", Shape: []int64{-1, 2}}},
		[]core.TensorDef{{Name: "out_x", Datatype: "FP32", Shape: []int64{-1, 2}}}
}

func typedServer(t *testing.T, workload *tensorWorkload) *grpcInferenceServer {
	workload.t = t
	oi := createTestOpenInferenceTrigger(t)
	oi.setWorkload(workload)
	return &grpcInferenceServer{trigger: oi}
}

func rawFP32(values ...float32) []byte {
	raw := make([]byte, 4*len(values))
	for i, value := range values {
		binary.LittleEndian.PutUint32(raw[4*i:], math.Float32bits(value))
	}
	return raw
}

func TestTypedPathHandsRawTensorsOverUntouched(t *testing.T) {
	workload := &tensorWorkload{}
	server := typedServer(t, workload)
	raw := rawFP32(1, 2)
	response, err := server.ModelInfer(context.Background(), &pb.ModelInferRequest{
		ModelName: "test-model", Id: "r1",
		Inputs:           []*pb.ModelInferRequest_InferInputTensor{{Name: "x", Datatype: "FP32", Shape: []int64{1, 2}}},
		RawInputContents: [][]byte{raw},
	})
	require.NoError(t, err)
	// the workload got the bytes of the request, not a copy
	require.Same(t, &raw[0], &workload.request.Inputs[0].Raw[0])
	require.Equal(t, "test-model", workload.request.ModelName)

	require.Equal(t, "r1", response.Id)
	require.Equal(t, "test-model", response.ModelName)
	require.Equal(t, "1.0", response.ModelVersion)
	require.Len(t, response.Outputs, 1)
	require.Equal(t, "out_x", response.Outputs[0].Name)
	require.Equal(t, []int64{1, 2}, response.Outputs[0].Shape)
	require.Nil(t, response.Outputs[0].Contents, "a raw request gets a raw answer")
	require.Equal(t, [][]byte{raw}, response.RawOutputContents)
}

func TestTypedPathPacksTypedContentsOnce(t *testing.T) {
	workload := &tensorWorkload{}
	server := typedServer(t, workload)
	response, err := server.ModelInfer(context.Background(), &pb.ModelInferRequest{
		ModelName: "test-model",
		Inputs: []*pb.ModelInferRequest_InferInputTensor{
			{Name: "f", Datatype: "FP32", Shape: []int64{2}, Contents: &pb.InferTensorContents{Fp32Contents: []float32{1.5, -2}}},
			{Name: "i", Datatype: "INT16", Shape: []int64{2}, Contents: &pb.InferTensorContents{IntContents: []int32{-3, 300}}},
			{Name: "u", Datatype: "UINT8", Shape: []int64{2}, Contents: &pb.InferTensorContents{UintContents: []uint32{0, 255}}},
			{Name: "l", Datatype: "INT64", Shape: []int64{1}, Contents: &pb.InferTensorContents{Int64Contents: []int64{-1 << 40}}},
			{Name: "b", Datatype: "BOOL", Shape: []int64{2}, Contents: &pb.InferTensorContents{BoolContents: []bool{true, false}}},
			{Name: "d", Datatype: "FP64", Shape: []int64{1}, Contents: &pb.InferTensorContents{Fp64Contents: []float64{math.Pi}}},
		},
	})
	require.NoError(t, err)
	require.Equal(t, rawFP32(1.5, -2), workload.request.Inputs[0].Raw)
	require.Equal(t, []byte{0xfd, 0xff, 0x2c, 0x01}, workload.request.Inputs[1].Raw, "INT16, little-endian")
	require.Equal(t, []byte{0, 255}, workload.request.Inputs[2].Raw)
	require.Len(t, workload.request.Inputs[3].Raw, 8)
	require.Equal(t, []byte{1, 0}, workload.request.Inputs[4].Raw)

	// a typed request gets a typed answer, with the same values
	require.Empty(t, response.RawOutputContents)
	require.Equal(t, []float32{1.5, -2}, response.Outputs[0].Contents.Fp32Contents)
	require.Equal(t, []int32{-3, 300}, response.Outputs[1].Contents.IntContents)
	require.Equal(t, []uint32{0, 255}, response.Outputs[2].Contents.UintContents)
	require.Equal(t, []int64{-1 << 40}, response.Outputs[3].Contents.Int64Contents)
	require.Equal(t, []bool{true, false}, response.Outputs[4].Contents.BoolContents)
	require.Equal(t, []float64{math.Pi}, response.Outputs[5].Contents.Fp64Contents)
}

func TestTypedPathRejectsWhatCannotBePacked(t *testing.T) {
	server := typedServer(t, &tensorWorkload{infer: func(*core.InferRequest) (*core.InferResponse, error) {
		t.Error("an invalid request must not reach the workload")
		return nil, nil
	}})
	for name, request := range map[string]*pb.ModelInferRequest{
		"value out of range": {Inputs: []*pb.ModelInferRequest_InferInputTensor{
			{Name: "i", Datatype: "INT8", Shape: []int64{1}, Contents: &pb.InferTensorContents{IntContents: []int32{300}}}}},
		"half precision as typed contents": {Inputs: []*pb.ModelInferRequest_InferInputTensor{
			{Name: "h", Datatype: "FP16", Shape: []int64{1}, Contents: &pb.InferTensorContents{Fp32Contents: []float32{1}}}}},
		"raw entries do not match the inputs": {
			Inputs:           []*pb.ModelInferRequest_InferInputTensor{{Name: "x", Datatype: "FP32", Shape: []int64{1}}},
			RawInputContents: [][]byte{rawFP32(1), rawFP32(2)}},
	} {
		request.ModelName = "test-model"
		_, err := server.ModelInfer(context.Background(), request)
		require.Equal(t, codes.InvalidArgument, status.Code(err), name)
	}
}

func TestTypedPathMapsTheErrorsOfTheWorkload(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code codes.Code
	}{
		{&core.InvalidInputError{Err: errors.New("input \"x\": expected shape [1 3], got [3]")}, codes.InvalidArgument},
		{core.ErrBusy, codes.ResourceExhausted},
		{core.ErrShutdown, codes.Unavailable},
		{errors.New("inference failed"), codes.Unknown},
	} {
		server := typedServer(t, &tensorWorkload{infer: func(*core.InferRequest) (*core.InferResponse, error) { return nil, tc.err }})
		_, err := server.ModelInfer(context.Background(), &pb.ModelInferRequest{
			ModelName:        "test-model",
			Inputs:           []*pb.ModelInferRequest_InferInputTensor{{Name: "x", Datatype: "FP32", Shape: []int64{1}}},
			RawInputContents: [][]byte{rawFP32(1)},
		})
		require.Equal(t, tc.code, status.Code(err), tc.err.Error())
	}
}

func TestModelMetadataComesFromTheWorkload(t *testing.T) {
	server := typedServer(t, &tensorWorkload{})
	metadata, err := server.ModelMetadata(context.Background(), &pb.ModelMetadataRequest{Name: "test-model"})
	require.NoError(t, err)
	require.Len(t, metadata.Inputs, 1)
	require.Equal(t, "x", metadata.Inputs[0].Name)
	require.Equal(t, []int64{-1, 2}, metadata.Inputs[0].Shape)
	require.Equal(t, "out_x", metadata.Outputs[0].Name)
}

func postInfer(oi *openInference, body string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	oi.handleModelInfer(recorder, httptest.NewRequest(http.MethodPost, "/v2/models/test-model/infer", strings.NewReader(body)))
	return recorder
}

func TestTypedPathPacksRESTDataOnce(t *testing.T) {
	workload := &tensorWorkload{}
	oi := typedServer(t, workload).trigger
	recorder := postInfer(oi, `{"id": "r7", "inputs": [
		{"name": "x", "datatype": "FP32", "shape": [1, 2], "data": [[1.5, -2]]},
		{"name": "n", "datatype": "INT16", "shape": [2], "data": [-3, 4]}],
		"outputs": [{"name": "out_x"}]}`)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())

	// the workload got the tensors packed, and the names of the outputs asked for
	require.Len(t, workload.request.Inputs, 2)
	require.Equal(t, rawFP32(1.5, -2), workload.request.Inputs[0].Raw)
	require.Equal(t, []byte{0xfd, 0xff, 0x04, 0x00}, workload.request.Inputs[1].Raw)
	require.Equal(t, []string{"out_x"}, workload.request.Outputs)
	require.Equal(t, "r7", workload.request.ID)

	var answer RESTInferenceResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &answer))
	require.Equal(t, "r7", answer.ID)
	require.Equal(t, "test-model", answer.ModelName)
	require.Len(t, answer.Outputs, 2)
	require.Equal(t, "out_x", answer.Outputs[0].Name)
	require.Equal(t, []int64{1, 2}, answer.Outputs[0].Shape)
	require.Equal(t, []any{1.5, -2.0}, answer.Outputs[0].Data)
	require.Equal(t, "INT16", answer.Outputs[1].Datatype)
	require.Equal(t, []any{-3.0, 4.0}, answer.Outputs[1].Data)
}

func TestTypedPathRefusesMalformedRESTTensors(t *testing.T) {
	workload := &tensorWorkload{}
	oi := typedServer(t, workload).trigger
	for name, body := range map[string]string{
		"more data than the shape": `{"inputs": [{"name": "x", "datatype": "FP32", "shape": [1, 2], "data": [1, 2, 3]}]}`,
		"a value of another type":  `{"inputs": [{"name": "x", "datatype": "INT8", "shape": [1], "data": [1.5]}]}`,
		"a value out of range":     `{"inputs": [{"name": "x", "datatype": "UINT8", "shape": [1], "data": [256]}]}`,
		"no shape":                 `{"inputs": [{"name": "x", "datatype": "FP32", "data": [1]}]}`,
	} {
		recorder := postInfer(oi, body)
		require.Equal(t, http.StatusBadRequest, recorder.Code, name)
		require.Nil(t, workload.request, name)
	}
}

func TestTypedPathMapsTheErrorsOfTheWorkloadOverREST(t *testing.T) {
	for _, tc := range []struct {
		err    error
		code   int
		reason string
	}{
		{&core.InvalidInputError{Err: errors.New("input \"x\": expected shape [1 3], got [1]")}, http.StatusBadRequest, ""},
		{core.ErrBusy, http.StatusServiceUnavailable, "busy"},
		{errors.New("inference failed"), http.StatusInternalServerError, ""},
	} {
		oi := typedServer(t, &tensorWorkload{infer: func(*core.InferRequest) (*core.InferResponse, error) { return nil, tc.err }}).trigger
		recorder := postInfer(oi, `{"inputs": [{"name": "x", "datatype": "FP32", "shape": [1], "data": [1]}]}`)
		require.Equal(t, tc.code, recorder.Code, tc.err.Error())
		require.Equal(t, tc.reason, recorder.Header().Get(core.GatewayErrorHeader), tc.err.Error())
		var answer ErrorResponse
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &answer))
		require.NotEmpty(t, answer.Error)
	}
}

func TestTypedPathRefusesAnAnswerThatDoesNotFitItsShape(t *testing.T) {
	oi := typedServer(t, &tensorWorkload{infer: func(*core.InferRequest) (*core.InferResponse, error) {
		return &core.InferResponse{Outputs: []core.Tensor{{Name: "y", Datatype: "FP32", Shape: []int64{3}, Raw: rawFP32(1, 2)}}}, nil
	}}).trigger
	recorder := postInfer(oi, `{"inputs": [{"name": "x", "datatype": "FP32", "shape": [1], "data": [1]}]}`)
	require.Equal(t, http.StatusInternalServerError, recorder.Code, recorder.Body.String())
}
