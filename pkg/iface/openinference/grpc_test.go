/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/

package openinference

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"testing"

	pb "github.com/scc-digitalhub/digitalhub-serverless/pkg/proto/inference/v2"
	"github.com/stretchr/testify/assert"
)

func TestGRPCServerLive(t *testing.T) {
	oi := createTestOpenInferenceTrigger(t)
	server := &grpcInferenceServer{trigger: oi}

	req := &pb.ServerLiveRequest{}
	resp, err := server.ServerLive(context.Background(), req)

	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.True(t, resp.Live)
}

func TestGRPCServerReady(t *testing.T) {
	oi := createTestOpenInferenceTrigger(t)
	server := &grpcInferenceServer{trigger: oi}

	req := &pb.ServerReadyRequest{}
	resp, err := server.ServerReady(context.Background(), req)

	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.True(t, resp.Ready)
}

func TestGRPCModelReady(t *testing.T) {
	oi := createTestOpenInferenceTrigger(t)
	server := &grpcInferenceServer{trigger: oi}

	t.Run("CorrectModelName", func(t *testing.T) {
		req := &pb.ModelReadyRequest{
			Name:    "test-model",
			Version: "1.0",
		}
		resp, err := server.ModelReady(context.Background(), req)

		assert.NoError(t, err)
		assert.NotNil(t, resp)
		assert.True(t, resp.Ready)
	})

	t.Run("WrongModelName", func(t *testing.T) {
		req := &pb.ModelReadyRequest{
			Name:    "wrong-model",
			Version: "1.0",
		}
		resp, err := server.ModelReady(context.Background(), req)

		assert.NoError(t, err)
		assert.NotNil(t, resp)
		assert.False(t, resp.Ready)
	})
}

func TestGRPCServerMetadata(t *testing.T) {
	oi := createTestOpenInferenceTrigger(t)
	server := &grpcInferenceServer{trigger: oi}

	req := &pb.ServerMetadataRequest{}
	resp, err := server.ServerMetadata(context.Background(), req)

	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Equal(t, "digitalhub-serverless", resp.Name)
	assert.NotEmpty(t, resp.Version)
}

func TestGRPCModelMetadata(t *testing.T) {
	oi := createTestOpenInferenceTrigger(t)
	server := &grpcInferenceServer{trigger: oi}

	req := &pb.ModelMetadataRequest{
		Name:    "test-model",
		Version: "1.0",
	}
	resp, err := server.ModelMetadata(context.Background(), req)

	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Equal(t, "test-model", resp.Name)
	// Note: gRPC proto uses Versions (plural), not Version
	assert.Len(t, resp.Inputs, 1)
	assert.Equal(t, "input", resp.Inputs[0].Name)
	assert.Equal(t, "FP32", resp.Inputs[0].Datatype)
	assert.Equal(t, []int64{1, 3}, resp.Inputs[0].Shape)
	assert.Len(t, resp.Outputs, 1)
	assert.Equal(t, "output", resp.Outputs[0].Name)
}

func TestConvertRESTToGRPCResponseMetadata(t *testing.T) {
	oi := createTestOpenInferenceTrigger(t)
	oi.configuration.ModelName = "configured-model"
	oi.configuration.ModelVersion = "42"
	server := &grpcInferenceServer{trigger: oi}

	for _, test := range []struct {
		name         string
		response     RESTInferenceResponse
		modelName    string
		modelVersion string
		id           string
	}{
		{
			name: "configuration defaults", response: RESTInferenceResponse{},
			modelName: "configured-model", modelVersion: "42", id: "request-id",
		},
		{
			name:      "explicit response values",
			response:  RESTInferenceResponse{ModelName: "response-model", ModelVersion: "7", ID: "response-id"},
			modelName: "response-model", modelVersion: "7", id: "response-id",
		},
		{
			name: "missing name", response: RESTInferenceResponse{ModelVersion: "7"},
			modelName: "configured-model", modelVersion: "7", id: "request-id",
		},
		{
			name: "missing version", response: RESTInferenceResponse{ModelName: "response-model"},
			modelName: "response-model", modelVersion: "42", id: "request-id",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			response, err := server.convertRESTToGRPCResponse(&test.response, "request-id", false)
			assert.NoError(t, err)
			assert.Equal(t, test.modelName, response.ModelName)
			assert.Equal(t, test.modelVersion, response.ModelVersion)
			assert.Equal(t, test.id, response.Id)
		})
	}
}

func TestConvertTensorContentsWithContents(t *testing.T) {
	oi := createTestOpenInferenceTrigger(t)
	server := &grpcInferenceServer{trigger: oi}

	t.Run("BOOL", func(t *testing.T) {
		contents := &pb.InferTensorContents{
			BoolContents: []bool{true, false, true},
		}
		result, err := server.convertTensorContents(contents, nil, 0, "BOOL", []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []bool{true, false, true}, result)
	})

	t.Run("INT32", func(t *testing.T) {
		contents := &pb.InferTensorContents{
			IntContents: []int32{1, 2, 3, 4},
		}
		result, err := server.convertTensorContents(contents, nil, 0, "INT32", []int64{1, 4})
		assert.NoError(t, err)
		assert.Equal(t, []int32{1, 2, 3, 4}, result)
	})

	t.Run("INT64", func(t *testing.T) {
		contents := &pb.InferTensorContents{
			Int64Contents: []int64{100, 200, 300},
		}
		result, err := server.convertTensorContents(contents, nil, 0, "INT64", []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []int64{100, 200, 300}, result)
	})

	t.Run("UINT32", func(t *testing.T) {
		contents := &pb.InferTensorContents{
			UintContents: []uint32{10, 20, 30},
		}
		result, err := server.convertTensorContents(contents, nil, 0, "UINT32", []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []uint32{10, 20, 30}, result)
	})

	t.Run("UINT64", func(t *testing.T) {
		contents := &pb.InferTensorContents{
			Uint64Contents: []uint64{1000, 2000, 3000},
		}
		result, err := server.convertTensorContents(contents, nil, 0, "UINT64", []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []uint64{1000, 2000, 3000}, result)
	})

	t.Run("FP32", func(t *testing.T) {
		contents := &pb.InferTensorContents{
			Fp32Contents: []float32{1.5, 2.5, 3.5},
		}
		result, err := server.convertTensorContents(contents, nil, 0, "FP32", []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []float32{1.5, 2.5, 3.5}, result)
	})

	t.Run("FP64", func(t *testing.T) {
		contents := &pb.InferTensorContents{
			Fp64Contents: []float64{1.123, 2.456, 3.789},
		}
		result, err := server.convertTensorContents(contents, nil, 0, "FP64", []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []float64{1.123, 2.456, 3.789}, result)
	})

	t.Run("BYTES", func(t *testing.T) {
		contents := &pb.InferTensorContents{
			BytesContents: [][]byte{[]byte("hello"), []byte("world")},
		}
		result, err := server.convertTensorContents(contents, nil, 0, "BYTES", []int64{1, 2})
		assert.NoError(t, err)
		assert.Equal(t, [][]byte{[]byte("hello"), []byte("world")}, result)
	})
}

func TestConvertTensorContentsWithRawContents(t *testing.T) {
	oi := createTestOpenInferenceTrigger(t)
	server := &grpcInferenceServer{trigger: oi}

	t.Run("BOOL", func(t *testing.T) {
		rawData := []byte{1, 0, 1}
		rawInputContents := [][]byte{rawData}
		result, err := server.convertTensorContents(nil, rawInputContents, 0, "BOOL", []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []bool{true, false, true}, result)
	})

	t.Run("INT8", func(t *testing.T) {
		rawData := make([]byte, 3)
		rawData[0] = 1
		rawData[1] = 254 // -2 as uint8
		rawData[2] = 3
		rawInputContents := [][]byte{rawData}
		result, err := server.convertTensorContents(nil, rawInputContents, 0, "INT8", []int64{1, 3})
		assert.NoError(t, err)
		expected := []int{1, -2, 3}
		assert.Equal(t, expected, result)
	})

	t.Run("UINT8", func(t *testing.T) {
		rawData := []byte{10, 20, 30}
		rawInputContents := [][]byte{rawData}
		result, err := server.convertTensorContents(nil, rawInputContents, 0, "UINT8", []int64{1, 3})
		assert.NoError(t, err)
		expected := []int{10, 20, 30}
		assert.Equal(t, expected, result)
	})

	t.Run("INT16", func(t *testing.T) {
		rawData := make([]byte, 6)
		vals := []int16{100, -200, 300}
		for i, v := range vals {
			binary.LittleEndian.PutUint16(rawData[i*2:i*2+2], uint16(v))
		}
		rawInputContents := [][]byte{rawData}
		result, err := server.convertTensorContents(nil, rawInputContents, 0, "INT16", []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []int16{100, -200, 300}, result)
	})

	t.Run("UINT16", func(t *testing.T) {
		rawData := make([]byte, 6)
		binary.LittleEndian.PutUint16(rawData[0:2], 100)
		binary.LittleEndian.PutUint16(rawData[2:4], 200)
		binary.LittleEndian.PutUint16(rawData[4:6], 300)
		rawInputContents := [][]byte{rawData}
		result, err := server.convertTensorContents(nil, rawInputContents, 0, "UINT16", []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []uint16{100, 200, 300}, result)
	})

	t.Run("INT32", func(t *testing.T) {
		rawData := make([]byte, 12)
		vals := []int32{1000, -2000, 3000}
		for i, v := range vals {
			binary.LittleEndian.PutUint32(rawData[i*4:i*4+4], uint32(v))
		}
		rawInputContents := [][]byte{rawData}
		result, err := server.convertTensorContents(nil, rawInputContents, 0, "INT32", []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []int32{1000, -2000, 3000}, result)
	})

	t.Run("UINT32", func(t *testing.T) {
		rawData := make([]byte, 12)
		binary.LittleEndian.PutUint32(rawData[0:4], 1000)
		binary.LittleEndian.PutUint32(rawData[4:8], 2000)
		binary.LittleEndian.PutUint32(rawData[8:12], 3000)
		rawInputContents := [][]byte{rawData}
		result, err := server.convertTensorContents(nil, rawInputContents, 0, "UINT32", []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []uint32{1000, 2000, 3000}, result)
	})

	t.Run("INT64", func(t *testing.T) {
		rawData := make([]byte, 24)
		vals := []int64{10000, -20000, 30000}
		for i, v := range vals {
			binary.LittleEndian.PutUint64(rawData[i*8:i*8+8], uint64(v))
		}
		rawInputContents := [][]byte{rawData}
		result, err := server.convertTensorContents(nil, rawInputContents, 0, "INT64", []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []int64{10000, -20000, 30000}, result)
	})

	t.Run("UINT64", func(t *testing.T) {
		rawData := make([]byte, 24)
		binary.LittleEndian.PutUint64(rawData[0:8], 10000)
		binary.LittleEndian.PutUint64(rawData[8:16], 20000)
		binary.LittleEndian.PutUint64(rawData[16:24], 30000)
		rawInputContents := [][]byte{rawData}
		result, err := server.convertTensorContents(nil, rawInputContents, 0, "UINT64", []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []uint64{10000, 20000, 30000}, result)
	})

	t.Run("FP32", func(t *testing.T) {
		rawData := make([]byte, 12)
		binary.LittleEndian.PutUint32(rawData[0:4], math.Float32bits(1.5))
		binary.LittleEndian.PutUint32(rawData[4:8], math.Float32bits(2.5))
		binary.LittleEndian.PutUint32(rawData[8:12], math.Float32bits(3.5))
		rawInputContents := [][]byte{rawData}
		result, err := server.convertTensorContents(nil, rawInputContents, 0, "FP32", []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []float32{1.5, 2.5, 3.5}, result)
	})

	t.Run("FP64", func(t *testing.T) {
		rawData := make([]byte, 24)
		binary.LittleEndian.PutUint64(rawData[0:8], math.Float64bits(1.123))
		binary.LittleEndian.PutUint64(rawData[8:16], math.Float64bits(2.456))
		binary.LittleEndian.PutUint64(rawData[16:24], math.Float64bits(3.789))
		rawInputContents := [][]byte{rawData}
		result, err := server.convertTensorContents(nil, rawInputContents, 0, "FP64", []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []float64{1.123, 2.456, 3.789}, result)
	})

	t.Run("BYTES", func(t *testing.T) {
		// Each raw BYTES element is a 4-byte little-endian length, then the bytes.
		rawData := binary.LittleEndian.AppendUint32(nil, 5)
		rawData = append(rawData, "hello"...)
		rawData = binary.LittleEndian.AppendUint32(rawData, 5)
		rawData = append(rawData, "world"...)
		rawInputContents := [][]byte{rawData}
		result, err := server.convertTensorContents(nil, rawInputContents, 0, "BYTES", []int64{1, 2})
		assert.NoError(t, err)
		assert.Equal(t, [][]byte{[]byte("hello"), []byte("world")}, result)
	})

	t.Run("NilContents", func(t *testing.T) {
		result, err := server.convertTensorContents(nil, nil, 0, "FP32", []int64{1, 3})
		assert.Error(t, err)
		assert.Nil(t, result)
	})

	t.Run("IndexOutOfRange", func(t *testing.T) {
		rawInputContents := [][]byte{[]byte{1, 2, 3}}
		result, err := server.convertTensorContents(nil, rawInputContents, 5, "INT8", []int64{1, 3})
		assert.Error(t, err)
		assert.Nil(t, result)
	})
}

func TestConvertDataToTensorContents(t *testing.T) {
	// The function's response is decoded with UseNumber, so production data is
	// []any of json.Number; native slices come from Go runtimes and tests.
	n := func(values ...string) []any {
		out := make([]any, len(values))
		for i, v := range values {
			out[i] = json.Number(v)
		}
		return out
	}
	for _, tc := range []struct {
		name     string
		datatype string
		data     any
		expected *pb.InferTensorContents
	}{
		{"BOOL native", "BOOL", []bool{true, false, true}, &pb.InferTensorContents{BoolContents: []bool{true, false, true}}},
		{"BOOL json", "BOOL", []any{true, false, true}, &pb.InferTensorContents{BoolContents: []bool{true, false, true}}},
		{"INT8 json", "INT8", n("-128", "127"), &pb.InferTensorContents{IntContents: []int32{-128, 127}}},
		{"INT16 json", "INT16", n("-32768", "32767"), &pb.InferTensorContents{IntContents: []int32{-32768, 32767}}},
		{"INT32 native", "INT32", []int32{1, 2, 3}, &pb.InferTensorContents{IntContents: []int32{1, 2, 3}}},
		{"INT32 float64", "INT32", []float64{1, 2, 3}, &pb.InferTensorContents{IntContents: []int32{1, 2, 3}}},
		{"INT32 json integral float", "INT32", n("10", "2.0", "1e2"), &pb.InferTensorContents{IntContents: []int32{10, 2, 100}}},
		{"INT64 native", "INT64", []int64{100, 200, 300}, &pb.InferTensorContents{Int64Contents: []int64{100, 200, 300}}},
		{"INT64 json full range", "INT64", n("-9223372036854775808", "9223372036854775807"), &pb.InferTensorContents{Int64Contents: []int64{math.MinInt64, math.MaxInt64}}},
		{"UINT8 json", "UINT8", n("0", "255"), &pb.InferTensorContents{UintContents: []uint32{0, 255}}},
		{"UINT16 json", "UINT16", n("65535"), &pb.InferTensorContents{UintContents: []uint32{65535}}},
		{"UINT32 native", "UINT32", []uint32{10, 20, 30}, &pb.InferTensorContents{UintContents: []uint32{10, 20, 30}}},
		{"UINT32 json", "UINT32", n("4294967295"), &pb.InferTensorContents{UintContents: []uint32{math.MaxUint32}}},
		{"UINT64 native", "UINT64", []uint64{1000, 2000}, &pb.InferTensorContents{Uint64Contents: []uint64{1000, 2000}}},
		{"UINT64 json full range", "UINT64", n("18446744073709551615"), &pb.InferTensorContents{Uint64Contents: []uint64{math.MaxUint64}}},
		{"FP32 native", "FP32", []float32{1.5, 2.5}, &pb.InferTensorContents{Fp32Contents: []float32{1.5, 2.5}}},
		{"FP32 float64", "FP32", []float64{1.5, 2.5}, &pb.InferTensorContents{Fp32Contents: []float32{1.5, 2.5}}},
		{"FP32 json", "FP32", n("1.5", "2", "-0.25"), &pb.InferTensorContents{Fp32Contents: []float32{1.5, 2, -0.25}}},
		{"FP64 native", "FP64", []float64{1.123, 2.456}, &pb.InferTensorContents{Fp64Contents: []float64{1.123, 2.456}}},
		{"FP64 json", "FP64", n("1.123", "1e-300"), &pb.InferTensorContents{Fp64Contents: []float64{1.123, 1e-300}}},
		{"BYTES native", "BYTES", [][]byte{[]byte("hello"), []byte("world")}, &pb.InferTensorContents{BytesContents: [][]byte{[]byte("hello"), []byte("world")}}},
		{"BYTES json", "BYTES", []any{"hello", "wörld"}, &pb.InferTensorContents{BytesContents: [][]byte{[]byte("hello"), []byte("wörld")}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := RESTInferOutputTensor{Name: "y", Datatype: tc.datatype, Data: tc.data}
			values, err := checkOutputTensor(&output, true)
			assert.NoError(t, err)
			assert.Equal(t, tc.expected, values.contents())
		})
	}
}

func TestBytesToTensor(t *testing.T) {
	t.Run("BOOL", func(t *testing.T) {
		data := []byte{1, 0, 1}
		result, err := BytesToTensor("BOOL", data, []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []bool{true, false, true}, result)
	})

	t.Run("INT8", func(t *testing.T) {
		data := make([]byte, 3)
		data[0] = 10
		data[1] = 236 // -20 as uint8
		data[2] = 30
		result, err := BytesToTensor("INT8", data, []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []int{10, -20, 30}, result)
	})

	t.Run("UINT8", func(t *testing.T) {
		data := []byte{10, 20, 30}
		result, err := BytesToTensor("UINT8", data, []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []int{10, 20, 30}, result)
	})

	t.Run("INT16", func(t *testing.T) {
		data := make([]byte, 6)
		vals := []int16{100, -200, 300}
		for i, v := range vals {
			binary.LittleEndian.PutUint16(data[i*2:i*2+2], uint16(v))
		}
		result, err := BytesToTensor("INT16", data, []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []int16{100, -200, 300}, result)
	})

	t.Run("INT16_InvalidLength", func(t *testing.T) {
		data := []byte{1, 2, 3} // Not a multiple of 2
		_, err := BytesToTensor("INT16", data, []int64{1, 3})
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "not a multiple of 2")
	})

	t.Run("UINT16", func(t *testing.T) {
		data := make([]byte, 6)
		binary.LittleEndian.PutUint16(data[0:2], 100)
		binary.LittleEndian.PutUint16(data[2:4], 200)
		binary.LittleEndian.PutUint16(data[4:6], 300)
		result, err := BytesToTensor("UINT16", data, []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []uint16{100, 200, 300}, result)
	})

	t.Run("INT32", func(t *testing.T) {
		data := make([]byte, 12)
		vals := []int32{1000, -2000, 3000}
		for i, v := range vals {
			binary.LittleEndian.PutUint32(data[i*4:i*4+4], uint32(v))
		}
		result, err := BytesToTensor("INT32", data, []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []int32{1000, -2000, 3000}, result)
	})

	t.Run("INT32_InvalidLength", func(t *testing.T) {
		data := []byte{1, 2, 3} // Not a multiple of 4
		_, err := BytesToTensor("INT32", data, []int64{1, 3})
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "not a multiple of 4")
	})

	t.Run("UINT32", func(t *testing.T) {
		data := make([]byte, 12)
		binary.LittleEndian.PutUint32(data[0:4], 1000)
		binary.LittleEndian.PutUint32(data[4:8], 2000)
		binary.LittleEndian.PutUint32(data[8:12], 3000)
		result, err := BytesToTensor("UINT32", data, []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []uint32{1000, 2000, 3000}, result)
	})

	t.Run("INT64", func(t *testing.T) {
		data := make([]byte, 24)
		vals := []int64{10000, -20000, 30000}
		for i, v := range vals {
			binary.LittleEndian.PutUint64(data[i*8:i*8+8], uint64(v))
		}
		result, err := BytesToTensor("INT64", data, []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []int64{10000, -20000, 30000}, result)
	})

	t.Run("INT64_InvalidLength", func(t *testing.T) {
		data := []byte{1, 2, 3, 4, 5} // Not a multiple of 8
		_, err := BytesToTensor("INT64", data, []int64{1, 3})
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "not a multiple of 8")
	})

	t.Run("UINT64", func(t *testing.T) {
		data := make([]byte, 24)
		binary.LittleEndian.PutUint64(data[0:8], 10000)
		binary.LittleEndian.PutUint64(data[8:16], 20000)
		binary.LittleEndian.PutUint64(data[16:24], 30000)
		result, err := BytesToTensor("UINT64", data, []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []uint64{10000, 20000, 30000}, result)
	})

	t.Run("FP32", func(t *testing.T) {
		data := make([]byte, 12)
		binary.LittleEndian.PutUint32(data[0:4], math.Float32bits(1.5))
		binary.LittleEndian.PutUint32(data[4:8], math.Float32bits(2.5))
		binary.LittleEndian.PutUint32(data[8:12], math.Float32bits(3.5))
		result, err := BytesToTensor("FP32", data, []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []float32{1.5, 2.5, 3.5}, result)
	})

	t.Run("FP32_InvalidLength", func(t *testing.T) {
		data := []byte{1, 2, 3} // Not a multiple of 4
		_, err := BytesToTensor("FP32", data, []int64{1, 3})
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "not a multiple of 4")
	})

	t.Run("FP64", func(t *testing.T) {
		data := make([]byte, 24)
		binary.LittleEndian.PutUint64(data[0:8], math.Float64bits(1.123))
		binary.LittleEndian.PutUint64(data[8:16], math.Float64bits(2.456))
		binary.LittleEndian.PutUint64(data[16:24], math.Float64bits(3.789))
		result, err := BytesToTensor("FP64", data, []int64{1, 3})
		assert.NoError(t, err)
		assert.Equal(t, []float64{1.123, 2.456, 3.789}, result)
	})

	t.Run("FP64_InvalidLength", func(t *testing.T) {
		data := []byte{1, 2, 3, 4, 5} // Not a multiple of 8
		_, err := BytesToTensor("FP64", data, []int64{1, 3})
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "not a multiple of 8")
	})

	t.Run("BYTES", func(t *testing.T) {
		data := binary.LittleEndian.AppendUint32(nil, 11)
		data = append(data, "hello world"...)
		data = binary.LittleEndian.AppendUint32(data, 0)
		result, err := BytesToTensor("BYTES", data, []int64{2})
		assert.NoError(t, err)
		assert.Equal(t, [][]byte{[]byte("hello world"), {}}, result)
	})

	t.Run("BYTES_Truncated", func(t *testing.T) {
		for _, data := range [][]byte{{1, 0}, {5, 0, 0, 0, 'a'}} {
			_, err := BytesToTensor("BYTES", data, []int64{1})
			assert.Error(t, err)
		}
	})

	t.Run("BF16", func(t *testing.T) {
		// 0x3F80 = 1.0, 0xC040 = -3.0 in BF16
		data := binary.LittleEndian.AppendUint16(nil, 0x3F80)
		data = binary.LittleEndian.AppendUint16(data, 0xC040)
		result, err := BytesToTensor("BF16", data, []int64{2})
		assert.NoError(t, err)
		assert.Equal(t, []float32{1, -3}, result)
	})

	t.Run("FP16", func(t *testing.T) {
		// Test FP16 to FP32 conversion
		// 0x3C00 = 1.0 in FP16
		// 0x4000 = 2.0 in FP16
		// 0x4200 = 3.0 in FP16
		data := make([]byte, 6)
		binary.LittleEndian.PutUint16(data[0:2], 0x3C00)
		binary.LittleEndian.PutUint16(data[2:4], 0x4000)
		binary.LittleEndian.PutUint16(data[4:6], 0x4200)
		result, err := BytesToTensor("FP16", data, []int64{1, 3})
		assert.NoError(t, err)
		floatResult, ok := result.([]float32)
		assert.True(t, ok)
		assert.Len(t, floatResult, 3)
		assert.InDelta(t, 1.0, floatResult[0], 0.001)
		assert.InDelta(t, 2.0, floatResult[1], 0.001)
		assert.InDelta(t, 3.0, floatResult[2], 0.001)
	})

	t.Run("FP16_InvalidLength", func(t *testing.T) {
		data := []byte{1, 2, 3} // Not a multiple of 2
		_, err := BytesToTensor("FP16", data, []int64{1, 3})
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "not a multiple of 2")
	})

	t.Run("UnsupportedDataType", func(t *testing.T) {
		data := []byte{1, 2, 3, 4}
		_, err := BytesToTensor("INVALID_TYPE", data, []int64{1, 4})
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported data type")
	})

	t.Run("CaseInsensitive", func(t *testing.T) {
		data := []byte{1, 0, 1}
		result, err := BytesToTensor("bool", data, []int64{1, 3}) // lowercase
		assert.NoError(t, err)
		assert.Equal(t, []bool{true, false, true}, result)
	})
}

// Note: The following tests are removed because they test private functions.
// The actual conversion logic is tested through integration tests.
