/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/

package openinference

// End-to-end conversion tests: client request -> event body the function receives
// -> function reply -> client response, over gRPC and REST. Function replies are
// written as nuclio's Python SDK encodes them (NaN as "NaN", ndarray.tolist() nested
// lists, numpy scalars as their repr string).

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nuclio/logger"
	nuclio "github.com/nuclio/nuclio-sdk-go"
	"github.com/nuclio/nuclio/pkg/processor/runtime"
	"github.com/nuclio/nuclio/pkg/processor/worker"
	pb "github.com/scc-digitalhub/digitalhub-serverless/pkg/proto/inference/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// scriptedRuntime records the event body and answers with a fixed reply.
type scriptedRuntime struct {
	runtime.Runtime
	body   []byte
	status int
	reply  string
}

func (r *scriptedRuntime) ProcessEvent(event nuclio.Event, _ logger.Logger) (interface{}, error) {
	r.body = append([]byte(nil), event.GetBody()...)
	return nuclio.Response{StatusCode: r.status, Body: []byte(r.reply)}, nil
}

func newScriptedTrigger(t *testing.T, status int, reply string) (*openInference, *scriptedRuntime) {
	oi := createTestOpenInferenceTrigger(t)
	r := &scriptedRuntime{status: status, reply: reply}
	w, err := worker.NewWorker(oi.Logger, 0, r)
	require.NoError(t, err)
	allocator, err := worker.NewSingletonWorkerAllocator(oi.Logger, w)
	require.NoError(t, err)
	oi.WorkerAllocator = allocator
	return oi, r
}

func fp32Input() []*pb.ModelInferRequest_InferInputTensor {
	return []*pb.ModelInferRequest_InferInputTensor{{Name: "x", Datatype: "FP32", Shape: []int64{1},
		Contents: &pb.InferTensorContents{Fp32Contents: []float32{1}}}}
}

// grpcReply runs a gRPC inference whose function answers reply with status 200.
func grpcReply(t *testing.T, reply string) (*pb.ModelInferResponse, error) {
	return grpcReplyStatus(t, http.StatusOK, reply)
}

func grpcReplyStatus(t *testing.T, code int, reply string) (*pb.ModelInferResponse, error) {
	oi, _ := newScriptedTrigger(t, code, reply)
	server := &grpcInferenceServer{trigger: oi}
	return server.ModelInfer(context.Background(), &pb.ModelInferRequest{ModelName: "test-model", Inputs: fp32Input()})
}

// grpcRequestBody runs a gRPC inference and returns the event body the function received.
func grpcRequestBody(t *testing.T, request *pb.ModelInferRequest) (map[string]any, error) {
	oi, r := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
	request.ModelName = "test-model"
	if _, err := (&grpcInferenceServer{trigger: oi}).ModelInfer(context.Background(), request); err != nil {
		return nil, err
	}
	var body map[string]any
	require.NoError(t, decodeJSON(r.body, &body))
	return body, nil
}

func restInfer(t *testing.T, code int, reply, request string) (*httptest.ResponseRecorder, *scriptedRuntime) {
	oi, r := newScriptedTrigger(t, code, reply)
	mux := http.NewServeMux()
	oi.registerRESTHandlers(mux)
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v2/models/test-model/infer", strings.NewReader(request)))
	return recorder, r
}

func restError(t *testing.T, recorder *httptest.ResponseRecorder) string {
	require.Equal(t, "application/json", recorder.Header().Get("Content-Type"))
	var body ErrorResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
	require.NotEmpty(t, body.Error)
	return body.Error
}

func output(name, datatype, shape, data string) string {
	return fmt.Sprintf(`{"outputs":[{"name":%q,"datatype":%q,"shape":%s,"data":%s}]}`, name, datatype, shape, data)
}

const fp32Request = `{"inputs":[{"name":"x","datatype":"FP32","shape":[1],"data":[1]}]}`

func inputData(t *testing.T, body map[string]any) any {
	inputs := body["inputs"].([]any)
	require.Len(t, inputs, 1)
	return inputs[0].(map[string]any)["data"]
}

func inputParameters(body map[string]any) map[string]any {
	parameters, _ := body["inputs"].([]any)[0].(map[string]any)["parameters"].(map[string]any)
	return parameters
}

func TestGRPCResponseTensorConversion(t *testing.T) {
	t.Run("BOOL from JSON booleans", func(t *testing.T) {
		response, err := grpcReply(t, output("y", "BOOL", "[3]", "[true,false,true]"))
		require.NoError(t, err)
		require.Equal(t, []bool{true, false, true}, response.Outputs[0].Contents.BoolContents)
	})

	t.Run("nested data from ndarray.tolist() is flattened row-major", func(t *testing.T) {
		response, err := grpcReply(t, output("y", "FP32", "[2,2]", "[[0.5,1.5],[2.5,3.5]]"))
		require.NoError(t, err)
		require.Equal(t, []float32{0.5, 1.5, 2.5, 3.5}, response.Outputs[0].Contents.Fp32Contents)
		response, err = grpcReply(t, output("y", "INT64", "[2,1,2]", "[[[1,2]],[[3,4]]]"))
		require.NoError(t, err)
		require.Equal(t, []int64{1, 2, 3, 4}, response.Outputs[0].Contents.Int64Contents)
		response, err = grpcReply(t, output("y", "BOOL", "[1,2]", "[[true,false]]"))
		require.NoError(t, err)
		require.Equal(t, []bool{true, false}, response.Outputs[0].Contents.BoolContents)
	})

	t.Run("non-finite floats as written by nuclio's encoder", func(t *testing.T) {
		response, err := grpcReply(t, output("y", "FP32", "[3]", `["NaN","Infinity","-Infinity"]`))
		require.NoError(t, err)
		values := response.Outputs[0].Contents.Fp32Contents
		require.True(t, math.IsNaN(float64(values[0])))
		require.True(t, math.IsInf(float64(values[1]), 1))
		require.True(t, math.IsInf(float64(values[2]), -1))
		response, err = grpcReply(t, output("y", "FP64", "[1]", `["NaN"]`))
		require.NoError(t, err)
		require.True(t, math.IsNaN(response.Outputs[0].Contents.Fp64Contents[0]))
	})

	t.Run("scalar data not wrapped in a list", func(t *testing.T) {
		response, err := grpcReply(t, output("y", "FP32", "[]", "3.5"))
		require.NoError(t, err)
		require.Equal(t, []float32{3.5}, response.Outputs[0].Contents.Fp32Contents)
		require.Equal(t, []int64{}, response.Outputs[0].Shape)
	})

	t.Run("missing shape is inferred", func(t *testing.T) {
		response, err := grpcReply(t, `{"outputs":[{"name":"y","datatype":"FP32","data":[[1,2],[3,4]]}]}`)
		require.NoError(t, err)
		require.Equal(t, []int64{4}, response.Outputs[0].Shape)
	})

	t.Run("64-bit integers keep full precision", func(t *testing.T) {
		response, err := grpcReply(t, output("y", "INT64", "[2]", "[-9223372036854775808,9223372036854775807]"))
		require.NoError(t, err)
		require.Equal(t, []int64{math.MinInt64, math.MaxInt64}, response.Outputs[0].Contents.Int64Contents)
		response, err = grpcReply(t, output("y", "UINT64", "[1]", "[18446744073709551615]"))
		require.NoError(t, err)
		require.Equal(t, []uint64{math.MaxUint64}, response.Outputs[0].Contents.Uint64Contents)
	})

	for _, tc := range []struct{ name, datatype, shape, data string }{
		{"numpy scalar repr", "FP32", "[1]", `["np.float32(1.5)"]`},
		{"numpy array repr", "FP32", "[2]", `"array([1., 2.], dtype=float32)"`},
		{"boolean in FP32", "FP32", "[1]", "[true]"},
		{"null element", "FP32", "[2]", "[1,null]"},
		{"object element", "FP32", "[1]", `[{"a":1}]`},
		{"number in BOOL", "BOOL", "[1]", "[1]"},
		{"numpy bool repr", "BOOL", "[1]", `["np.True_"]`},
		{"INT32 overflow", "INT32", "[1]", "[3000000000]"},
		{"INT8 overflow", "INT8", "[1]", "[300]"},
		{"INT16 underflow", "INT16", "[1]", "[-32769]"},
		{"UINT8 negative", "UINT8", "[1]", "[-1]"},
		{"UINT32 overflow", "UINT32", "[1]", "[4294967296]"},
		{"INT64 overflow", "INT64", "[1]", "[9223372036854775808]"},
		{"UINT64 overflow", "UINT64", "[1]", "[18446744073709551616]"},
		{"fractional INT64", "INT64", "[1]", "[1.7]"},
		{"NaN in INT32", "INT32", "[1]", `["NaN"]`},
		{"shape larger than data", "FP32", "[2,2]", "[1,2,3]"},
		{"shape smaller than data", "FP32", "[1]", "[1,2]"},
		{"negative dimension", "FP32", "[-1]", "[1]"},
		{"lower-case datatype", "fp32", "[1]", "[1.5]"},
		{"unknown datatype", "FP8", "[1]", "[1]"},
		{"missing datatype", "", "[1]", "[1]"},
		{"number in BYTES", "BYTES", "[1]", "[1]"},
	} {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			_, err := grpcReply(t, output("y", tc.datatype, tc.shape, tc.data))
			require.Equal(t, codes.Internal, status.Code(err), "error: %v", err)
			require.Contains(t, status.Convert(err).Message(), "invalid function response")
		})
	}
}

func TestGRPCResponseRawOutputs(t *testing.T) {
	t.Run("FP16 outputs use raw_output_contents", func(t *testing.T) {
		response, err := grpcReply(t, output("y", "FP16", "[3]", "[1.0,-2.0,65504]"))
		require.NoError(t, err)
		require.Nil(t, response.Outputs[0].Contents)
		require.Len(t, response.RawOutputContents, 1)
		raw := response.RawOutputContents[0]
		require.Equal(t, []uint16{0x3C00, 0xC000, 0x7BFF}, []uint16{
			binary.LittleEndian.Uint16(raw[0:]), binary.LittleEndian.Uint16(raw[2:]), binary.LittleEndian.Uint16(raw[4:])})
	})

	t.Run("BF16 outputs use raw_output_contents", func(t *testing.T) {
		response, err := grpcReply(t, output("y", "BF16", "[2]", "[1.0,-3.0]"))
		require.NoError(t, err)
		require.Equal(t, [][]byte{{0x80, 0x3F, 0x40, 0xC0}}, response.RawOutputContents)
	})

	t.Run("one raw-only output makes every output raw", func(t *testing.T) {
		response, err := grpcReply(t, `{"outputs":[
			{"name":"a","datatype":"FP32","shape":[1],"data":[1.5]},
			{"name":"b","datatype":"FP16","shape":[1],"data":[1.0]}]}`)
		require.NoError(t, err)
		require.Len(t, response.RawOutputContents, 2)
		for _, tensor := range response.Outputs {
			require.Nil(t, tensor.Contents)
		}
		require.Equal(t, math.Float32bits(1.5), binary.LittleEndian.Uint32(response.RawOutputContents[0]))
	})

	t.Run("raw requests get raw responses", func(t *testing.T) {
		oi, _ := newScriptedTrigger(t, http.StatusOK, `{"outputs":[
			{"name":"a","datatype":"INT64","shape":[2],"data":[-1,7]},
			{"name":"b","datatype":"BYTES","shape":[2],"data":["ab",""]}]}`)
		response, err := (&grpcInferenceServer{trigger: oi}).ModelInfer(context.Background(), &pb.ModelInferRequest{
			ModelName:        "test-model",
			Inputs:           []*pb.ModelInferRequest_InferInputTensor{{Name: "x", Datatype: "FP32", Shape: []int64{1}}},
			RawInputContents: [][]byte{binary.LittleEndian.AppendUint32(nil, math.Float32bits(1))},
		})
		require.NoError(t, err)
		require.Len(t, response.RawOutputContents, 2)
		decoded, err := BytesToTensor("INT64", response.RawOutputContents[0], []int64{2})
		require.NoError(t, err)
		require.Equal(t, []int64{-1, 7}, decoded)
		decoded, err = BytesToTensor("BYTES", response.RawOutputContents[1], []int64{2})
		require.NoError(t, err)
		require.Equal(t, [][]byte{[]byte("ab"), {}}, decoded)
	})
}

// TestRawRoundTrip encodes each datatype's values as raw output and decodes them
// back the way raw inputs are read.
func TestRawRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		datatype string
		data     string
		expected any
	}{
		{"BOOL", "[true,false]", []bool{true, false}},
		{"INT8", "[-128,127]", []int{-128, 127}},
		{"UINT8", "[0,255]", []int{0, 255}},
		{"INT16", "[-32768,32767]", []int16{-32768, 32767}},
		{"UINT16", "[0,65535]", []uint16{0, 65535}},
		{"INT32", "[-2147483648,2147483647]", []int32{math.MinInt32, math.MaxInt32}},
		{"UINT32", "[4294967295]", []uint32{math.MaxUint32}},
		{"INT64", "[-9223372036854775808,9223372036854775807]", []int64{math.MinInt64, math.MaxInt64}},
		{"UINT64", "[18446744073709551615]", []uint64{math.MaxUint64}},
		{"FP16", "[1,-2,0.5,6.103515625e-05]", []float32{1, -2, 0.5, 6.103515625e-05}},
		{"BF16", "[1,-3,256]", []float32{1, -3, 256}},
		{"FP32", "[1.5,-0.25]", []float32{1.5, -0.25}},
		{"FP64", "[1e-300,2.5]", []float64{1e-300, 2.5}},
		{"BYTES", `["ab","","wörld"]`, [][]byte{[]byte("ab"), {}, []byte("wörld")}},
	} {
		t.Run(tc.datatype, func(t *testing.T) {
			response, err := Deserialize([]byte(output("y", tc.datatype, "null", tc.data)))
			require.NoError(t, err)
			server := &grpcInferenceServer{trigger: createTestOpenInferenceTrigger(t)}
			grpcResponse, err := server.convertRESTToGRPCResponse(response, "id", true)
			require.NoError(t, err)
			decoded, err := BytesToTensor(tc.datatype, grpcResponse.RawOutputContents[0], grpcResponse.Outputs[0].Shape)
			require.NoError(t, err)
			require.Equal(t, tc.expected, decoded)
		})
	}
}

func TestGRPCResponseBytes(t *testing.T) {
	t.Run("plain strings become their UTF-8 bytes", func(t *testing.T) {
		response, err := grpcReply(t, output("y", "BYTES", "[2]", `["HELLO","wörld"]`))
		require.NoError(t, err)
		require.Equal(t, [][]byte{[]byte("HELLO"), []byte("wörld")}, response.Outputs[0].Contents.BytesContents)
	})

	t.Run("base64 strings flagged by content_type are decoded", func(t *testing.T) {
		binaryData := []byte{0xff, 0x00, 0xfe}
		reply := fmt.Sprintf(`{"outputs":[{"name":"y","datatype":"BYTES","shape":[1],"parameters":{"content_type":"base64","other":1},"data":[%q]}]}`,
			base64.StdEncoding.EncodeToString(binaryData))
		response, err := grpcReply(t, reply)
		require.NoError(t, err)
		require.Equal(t, [][]byte{binaryData}, response.Outputs[0].Contents.BytesContents)
		require.NotContains(t, response.Outputs[0].Parameters, ContentTypeParameter, "gRPC carries decoded bytes")
		require.Equal(t, int64(1), response.Outputs[0].Parameters["other"].GetInt64Param())
	})

	t.Run("invalid base64 is rejected", func(t *testing.T) {
		_, err := grpcReply(t, `{"outputs":[{"name":"y","datatype":"BYTES","shape":[1],"parameters":{"content_type":"base64"},"data":["not base64!"]}]}`)
		require.Equal(t, codes.Internal, status.Code(err))
	})
}

func TestGRPCResponseParameters(t *testing.T) {
	response, err := grpcReply(t, `{"parameters":{"temperature":0.7,"zero":0.0,"big":1e20,"count":3,"negative":-4,
		"huge":18446744073709551615,"flag":true,"name":"x","list":[1,2],"object":{"a":1},"none":null},"outputs":[]}`)
	require.NoError(t, err)
	parameters := response.Parameters
	require.Equal(t, 0.7, parameters["temperature"].GetDoubleParam())
	require.IsType(t, &pb.InferParameter_DoubleParam{}, parameters["zero"].GetParameterChoice(), "0.0 stays a float")
	require.Equal(t, 1e20, parameters["big"].GetDoubleParam())
	require.Equal(t, int64(3), parameters["count"].GetInt64Param())
	require.Equal(t, int64(-4), parameters["negative"].GetInt64Param())
	require.Equal(t, uint64(math.MaxUint64), parameters["huge"].GetUint64Param())
	require.True(t, parameters["flag"].GetBoolParam())
	require.Equal(t, "x", parameters["name"].GetStringParam())
	require.Equal(t, "[1,2]", parameters["list"].GetStringParam())
	require.Equal(t, `{"a":1}`, parameters["object"].GetStringParam())
	require.NotContains(t, parameters, "none")
}

func TestGRPCFunctionErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		code    codes.Code
		message string
	}{
		{"protocol error body", http.StatusBadRequest, `{"error":"bad input"}`, codes.InvalidArgument, "bad input"},
		{"internal error", http.StatusInternalServerError, `{"error":"boom"}`, codes.Internal, "boom"},
		{"unavailable", http.StatusServiceUnavailable, `{"error":"loading"}`, codes.Unavailable, "loading"},
		{"not found", http.StatusNotFound, `{"error":"gone"}`, codes.NotFound, "gone"},
		{"plain text body", http.StatusInternalServerError, "Traceback: ValueError\n", codes.Internal, "Traceback: ValueError"},
		{"structured error", http.StatusBadRequest, `{"error":{"field":"x"}}`, codes.InvalidArgument, `{"field":"x"}`},
		{"empty body", http.StatusBadGateway, "", codes.Internal, "Bad Gateway"},
		{"non-JSON success body", http.StatusOK, "not json", codes.Internal, "invalid function response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := grpcReplyStatus(t, tc.status, tc.body)
			require.Equal(t, tc.code, status.Code(err), "error: %v", err)
			require.Contains(t, status.Convert(err).Message(), tc.message)
		})
	}

	t.Run("long messages are truncated", func(t *testing.T) {
		_, err := grpcReplyStatus(t, http.StatusInternalServerError, strings.Repeat("x", 3*maxErrorMessage))
		require.Less(t, len(status.Convert(err).Message()), maxErrorMessage+10)
	})
}

func TestGRPCRequestConversion(t *testing.T) {
	t.Run("BYTES valid UTF-8 reaches the function as plain strings", func(t *testing.T) {
		body, err := grpcRequestBody(t, &pb.ModelInferRequest{Inputs: []*pb.ModelInferRequest_InferInputTensor{{
			Name: "x", Datatype: "BYTES", Shape: []int64{2},
			Contents: &pb.InferTensorContents{BytesContents: [][]byte{[]byte("hello"), []byte("wörld")}}}}})
		require.NoError(t, err)
		require.Equal(t, []any{"hello", "wörld"}, inputData(t, body))
		require.NotContains(t, inputParameters(body), ContentTypeParameter)
	})

	t.Run("BYTES binary reaches the function as flagged base64", func(t *testing.T) {
		binaryData := []byte{0xff, 0xfe}
		body, err := grpcRequestBody(t, &pb.ModelInferRequest{Inputs: []*pb.ModelInferRequest_InferInputTensor{{
			Name: "x", Datatype: "BYTES", Shape: []int64{2},
			Contents: &pb.InferTensorContents{BytesContents: [][]byte{[]byte("text"), binaryData}}}}})
		require.NoError(t, err)
		require.Equal(t, []any{base64.StdEncoding.EncodeToString([]byte("text")), base64.StdEncoding.EncodeToString(binaryData)}, inputData(t, body))
		require.Equal(t, ContentTypeBase64, inputParameters(body)[ContentTypeParameter])
	})

	t.Run("raw BYTES are split on their length prefixes", func(t *testing.T) {
		var raw []byte
		for _, element := range []string{"ab", "cde", ""} {
			raw = binary.LittleEndian.AppendUint32(raw, uint32(len(element)))
			raw = append(raw, element...)
		}
		body, err := grpcRequestBody(t, &pb.ModelInferRequest{
			Inputs:           []*pb.ModelInferRequest_InferInputTensor{{Name: "x", Datatype: "BYTES", Shape: []int64{3}}},
			RawInputContents: [][]byte{raw}})
		require.NoError(t, err)
		require.Equal(t, []any{"ab", "cde", ""}, inputData(t, body))
	})

	t.Run("scalar shape reaches the function as [] not null", func(t *testing.T) {
		body, err := grpcRequestBody(t, &pb.ModelInferRequest{Inputs: []*pb.ModelInferRequest_InferInputTensor{{
			Name: "x", Datatype: "FP32", Contents: &pb.InferTensorContents{Fp32Contents: []float32{2.5}}}}})
		require.NoError(t, err)
		require.Equal(t, []any{}, body["inputs"].([]any)[0].(map[string]any)["shape"])
	})

	t.Run("raw FP16 and BF16 reach the function as floats", func(t *testing.T) {
		for datatype, raw := range map[string][]byte{"FP16": {0x00, 0x3C, 0x00, 0xC0}, "BF16": {0x80, 0x3F, 0x00, 0xC0}} {
			body, err := grpcRequestBody(t, &pb.ModelInferRequest{
				Inputs:           []*pb.ModelInferRequest_InferInputTensor{{Name: "x", Datatype: datatype, Shape: []int64{2}}},
				RawInputContents: [][]byte{raw}})
			require.NoError(t, err)
			require.Equal(t, []any{json.Number("1"), json.Number("-2")}, inputData(t, body), datatype)
		}
	})

	t.Run("double and uint64 parameters are forwarded", func(t *testing.T) {
		body, err := grpcRequestBody(t, &pb.ModelInferRequest{
			Parameters: map[string]*pb.InferParameter{
				"temperature": {ParameterChoice: &pb.InferParameter_DoubleParam{DoubleParam: 0.7}},
				"seed":        {ParameterChoice: &pb.InferParameter_Uint64Param{Uint64Param: math.MaxUint64}},
			},
			Inputs: fp32Input()})
		require.NoError(t, err)
		require.Equal(t, map[string]any{"temperature": json.Number("0.7"), "seed": json.Number("18446744073709551615")}, body["parameters"])
	})

	raw4 := [][]byte{{0, 0, 0, 0}}
	for _, tc := range []struct {
		name  string
		input *pb.ModelInferRequest_InferInputTensor
		raw   [][]byte
	}{
		{"contents fewer than shape", &pb.ModelInferRequest_InferInputTensor{Datatype: "FP32", Shape: []int64{2, 2},
			Contents: &pb.InferTensorContents{Fp32Contents: []float32{1, 2, 3}}}, nil},
		{"raw fewer than shape", &pb.ModelInferRequest_InferInputTensor{Datatype: "FP32", Shape: []int64{2}}, raw4},
		{"raw more than shape", &pb.ModelInferRequest_InferInputTensor{Datatype: "UINT8", Shape: []int64{2}}, raw4},
		{"negative dimension", &pb.ModelInferRequest_InferInputTensor{Datatype: "FP32", Shape: []int64{-1}}, raw4},
		{"raw BYTES element count", &pb.ModelInferRequest_InferInputTensor{Datatype: "BYTES", Shape: []int64{2}}, [][]byte{{1, 0, 0, 0, 'a'}}},
		{"raw BYTES truncated", &pb.ModelInferRequest_InferInputTensor{Datatype: "BYTES", Shape: []int64{1}}, [][]byte{{9, 0, 0, 0, 'a'}}},
		{"INT8 out of range", &pb.ModelInferRequest_InferInputTensor{Datatype: "INT8", Shape: []int64{2},
			Contents: &pb.InferTensorContents{IntContents: []int32{-1, 500}}}, nil},
		{"INT16 out of range", &pb.ModelInferRequest_InferInputTensor{Datatype: "INT16", Shape: []int64{1},
			Contents: &pb.InferTensorContents{IntContents: []int32{-40000}}}, nil},
		{"UINT8 out of range", &pb.ModelInferRequest_InferInputTensor{Datatype: "UINT8", Shape: []int64{1},
			Contents: &pb.InferTensorContents{UintContents: []uint32{256}}}, nil},
		{"UINT16 out of range", &pb.ModelInferRequest_InferInputTensor{Datatype: "UINT16", Shape: []int64{1},
			Contents: &pb.InferTensorContents{UintContents: []uint32{70000}}}, nil},
		{"lower-case datatype in contents", &pb.ModelInferRequest_InferInputTensor{Datatype: "fp32", Shape: []int64{1},
			Contents: &pb.InferTensorContents{Fp32Contents: []float32{1}}}, nil},
		{"lower-case datatype in raw", &pb.ModelInferRequest_InferInputTensor{Datatype: "fp32", Shape: []int64{1}}, raw4},
		{"BF16 in contents", &pb.ModelInferRequest_InferInputTensor{Datatype: "BF16", Shape: []int64{1},
			Contents: &pb.InferTensorContents{Fp32Contents: []float32{1}}}, nil},
	} {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			tc.input.Name = "x"
			_, err := grpcRequestBody(t, &pb.ModelInferRequest{Inputs: []*pb.ModelInferRequest_InferInputTensor{tc.input}, RawInputContents: tc.raw})
			require.Equal(t, codes.InvalidArgument, status.Code(err), "error: %v", err)
		})
	}

	t.Run("accepts boundary integer values", func(t *testing.T) {
		body, err := grpcRequestBody(t, &pb.ModelInferRequest{Inputs: []*pb.ModelInferRequest_InferInputTensor{{
			Name: "x", Datatype: "INT8", Shape: []int64{2}, Contents: &pb.InferTensorContents{IntContents: []int32{-128, 127}}}}})
		require.NoError(t, err)
		require.Equal(t, []any{json.Number("-128"), json.Number("127")}, inputData(t, body))
	})
}

func TestRESTBytes(t *testing.T) {
	t.Run("plain strings round trip unchanged", func(t *testing.T) {
		recorder, r := restInfer(t, http.StatusOK, output("y", "BYTES", "[2]", `["HELLO","WÖRLD"]`),
			`{"inputs":[{"name":"x","datatype":"BYTES","shape":[2],"data":["hello","wörld"]}]}`)
		require.Contains(t, string(r.body), `"data":["hello","wörld"]`)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		var response RESTInferenceResponse
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
		require.Equal(t, []any{"HELLO", "WÖRLD"}, response.Outputs[0].Data)
	})

	t.Run("flagged base64 output is returned with its flag", func(t *testing.T) {
		reply := `{"outputs":[{"name":"y","datatype":"BYTES","shape":[1],"parameters":{"content_type":"base64"},"data":["/wA="]}]}`
		recorder, _ := restInfer(t, http.StatusOK, reply, fp32Request)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		require.JSONEq(t, `{"model_name":"test-model","model_version":"1.0","outputs":[
			{"name":"y","datatype":"BYTES","shape":[1],"parameters":{"content_type":"base64"},"data":["/wA="]}]}`, recorder.Body.String())
	})

	t.Run("flagged base64 input must be valid", func(t *testing.T) {
		recorder, _ := restInfer(t, http.StatusOK, `{"outputs":[]}`,
			`{"inputs":[{"name":"x","datatype":"BYTES","shape":[1],"parameters":{"content_type":"base64"},"data":["not base64!"]}]}`)
		require.Equal(t, http.StatusBadRequest, recorder.Code)
		require.Contains(t, restError(t, recorder), "base64")
	})
}

func TestRESTInputValidation(t *testing.T) {
	for _, tc := range []struct{ name, request, message string }{
		{"shape mismatch", `{"inputs":[{"name":"x","datatype":"FP32","shape":[2,2],"data":[1,2,3]}]}`, "holds 4 elements but 3"},
		{"missing shape", `{"inputs":[{"name":"x","datatype":"FP32","data":[1]}]}`, "missing shape"},
		{"lower-case datatype", `{"inputs":[{"name":"x","datatype":"fp32","shape":[1],"data":[1]}]}`, "upper-case"},
		{"unknown datatype", `{"inputs":[{"name":"x","datatype":"FP8","shape":[1],"data":[1]}]}`, "unsupported datatype"},
		{"string in FP32", `{"inputs":[{"name":"x","datatype":"FP32","shape":[1],"data":["1.5"]}]}`, "expected a number"},
		{"INT8 out of range", `{"inputs":[{"name":"x","datatype":"INT8","shape":[1],"data":[200]}]}`, "out of range"},
		{"number in BYTES", `{"inputs":[{"name":"x","datatype":"BYTES","shape":[1],"data":[1]}]}`, "expected a string"},
		{"binary data extension", `{"inputs":[{"name":"x","datatype":"FP32","shape":[1],"parameters":{"binary_data_size":4}}]}`, "binary data extension"},
		{"null data", `{"inputs":[{"name":"x","datatype":"FP32","shape":[1],"data":null}]}`, "holds 1 elements but 0"},
	} {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			recorder, r := restInfer(t, http.StatusOK, `{"outputs":[]}`, tc.request)
			require.Equal(t, http.StatusBadRequest, recorder.Code)
			require.Contains(t, restError(t, recorder), tc.message)
			require.Nil(t, r.body, "an invalid request must not reach the function")
		})
	}

	t.Run("rejects the binary data extension header", func(t *testing.T) {
		oi, r := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
		mux := http.NewServeMux()
		oi.registerRESTHandlers(mux)
		header := `{"inputs":[{"name":"x","datatype":"FP32","shape":[1],"parameters":{"binary_data_size":4}}]}`
		request := httptest.NewRequest(http.MethodPost, "/v2/models/test-model/infer", strings.NewReader(header+"\x00\x00\x80\x3f"))
		request.Header.Set("Inference-Header-Content-Length", fmt.Sprint(len(header)))
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, request)
		require.Equal(t, http.StatusBadRequest, recorder.Code)
		require.Contains(t, restError(t, recorder), "binary data extension is not supported")
		require.Nil(t, r.body)
	})

	t.Run("nested and scalar inputs are accepted as sent", func(t *testing.T) {
		recorder, r := restInfer(t, http.StatusOK, `{"outputs":[]}`, `{"inputs":[
			{"name":"x","datatype":"FP32","shape":[2,2],"data":[[1,2],[3,4]]},
			{"name":"s","datatype":"INT64","shape":[],"data":9223372036854775807},
			{"name":"e","datatype":"FP32","shape":[0],"data":[]}]}`)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		require.Contains(t, string(r.body), `"data":[[1,2],[3,4]]`)
		require.Contains(t, string(r.body), `"data":9223372036854775807`)
	})
}

func TestRESTResponseValidation(t *testing.T) {
	t.Run("nested output and NaN strings are returned as the function wrote them", func(t *testing.T) {
		recorder, _ := restInfer(t, http.StatusOK, output("y", "FP32", "[2,2]", `[[1,"NaN"],[3,"-Infinity"]]`), fp32Request)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		require.Contains(t, recorder.Body.String(), `"data":[[1,"NaN"],[3,"-Infinity"]]`)
	})

	t.Run("missing shape is inferred", func(t *testing.T) {
		recorder, _ := restInfer(t, http.StatusOK, `{"outputs":[{"name":"y","datatype":"FP32","data":[1,2]}]}`, fp32Request)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		require.Contains(t, recorder.Body.String(), `"shape":[2]`)
	})

	for _, tc := range []struct{ name, reply string }{
		{"numpy scalar repr", output("y", "FP32", "[1]", `["np.float32(1.5)"]`)},
		{"shape mismatch", output("y", "FP32", "[2]", "[1]")},
		{"INT32 overflow", output("y", "INT32", "[1]", "[3000000000]")},
		{"missing datatype", `{"outputs":[{"name":"y","shape":[1],"data":[1]}]}`},
	} {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			recorder, _ := restInfer(t, http.StatusOK, tc.reply, fp32Request)
			require.Equal(t, http.StatusInternalServerError, recorder.Code)
			require.Contains(t, restError(t, recorder), `Invalid function response: output "y"`)
		})
	}

	t.Run("function errors keep their status and message", func(t *testing.T) {
		recorder, _ := restInfer(t, http.StatusBadRequest, `{"error":"bad input"}`, fp32Request)
		require.Equal(t, http.StatusBadRequest, recorder.Code)
		require.Equal(t, "bad input", restError(t, recorder))
		recorder, _ = restInfer(t, http.StatusInternalServerError, "Traceback: ValueError", fp32Request)
		require.Equal(t, http.StatusInternalServerError, recorder.Code)
		require.Equal(t, "Traceback: ValueError", restError(t, recorder))
	})

	t.Run("missing status code means OK", func(t *testing.T) {
		recorder, _ := restInfer(t, 0, `{"outputs":[]}`, fp32Request)
		require.Equal(t, http.StatusOK, recorder.Code)
	})

	t.Run("routing errors are JSON", func(t *testing.T) {
		oi := createTestOpenInferenceTrigger(t)
		mux := http.NewServeMux()
		oi.registerRESTHandlers(mux)
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v2/models/other/infer", strings.NewReader(fp32Request)))
		require.Equal(t, http.StatusNotFound, recorder.Code)
		require.Equal(t, "Model not found", restError(t, recorder))
	})
}

// TestHalfPrecisionConversion checks every FP16 and BF16 value round-trips, and
// that rounding is to nearest even.
func TestHalfPrecisionConversion(t *testing.T) {
	for bits := 0; bits <= 0xFFFF; bits++ {
		half := uint16(bits)
		if f := float16ToFloat32(half); math.IsNaN(float64(f)) {
			got := float32ToFloat16(f)
			require.True(t, got&0x7C00 == 0x7C00 && got&0x03FF != 0, "FP16 NaN %#04x -> %#04x", half, got)
		} else {
			require.Equal(t, half, float32ToFloat16(f), "FP16 %#04x (%v)", half, f)
		}
		if f := bfloat16ToFloat32(half); math.IsNaN(float64(f)) {
			got := float32ToBFloat16(f)
			require.True(t, got&0x7F80 == 0x7F80 && got&0x007F != 0, "BF16 NaN %#04x -> %#04x", half, got)
		} else {
			require.Equal(t, half, float32ToBFloat16(f), "BF16 %#04x (%v)", half, f)
		}
	}

	for _, tc := range []struct {
		value    float64
		expected uint16
	}{
		{1 + math.Pow(2, -11), 0x3C00},   // tie, rounds to even
		{1 + 3*math.Pow(2, -11), 0x3C02}, // tie, rounds to even
		{1 + 1.5*math.Pow(2, -11), 0x3C01},
		{65519, 0x7BFF},
		{65520, 0x7C00}, // tie past the largest finite value: Inf
		{1e10, 0x7C00},
		{-1e10, 0xFC00},
		{math.Pow(2, -25), 0x0000}, // tie, half the smallest subnormal
		{1.5 * math.Pow(2, -25), 0x0001},
		{math.Pow(2, -14) - math.Pow(2, -25), 0x0400}, // tie above the largest subnormal: to even, the smallest normal
		{1e-10, 0x0000},
		{math.Copysign(0, -1), 0x8000},
	} {
		require.Equal(t, tc.expected, float32ToFloat16(float32(tc.value)), "FP16 of %v", tc.value)
	}

	require.Equal(t, uint16(0x3F80), float32ToBFloat16(float32(1+math.Pow(2, -8))))   // tie, to even
	require.Equal(t, uint16(0x3F82), float32ToBFloat16(float32(1+3*math.Pow(2, -8)))) // tie, to even
	require.Equal(t, uint16(0x7F80), float32ToBFloat16(math.MaxFloat32))              // rounds to Inf
}
