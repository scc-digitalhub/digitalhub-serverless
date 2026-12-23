/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/

package openinference

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	pb "github.com/scc-digitalhub/digitalhub-serverless/pkg/proto/inference/v2"
)

// The cost of the interface itself for an image tensor, FP32 1×3×224×224, on
// each way to a function that answers 1000 scores. The function costs nothing
// here: what is measured is the validation and the conversion.

const benchElements = 3 * 224 * 224

var benchReply = func() []byte {
	scores := make([]float32, 1000)
	for i := range scores {
		scores[i] = float32(i) / 1000
	}
	data, _ := json.Marshal(scores)
	return []byte(`{"outputs":[{"name":"output","datatype":"FP32","shape":[1,1000],"data":` + string(data) + `}]}`)
}()

func benchInterface(b *testing.B) *openInference {
	configuration, err := NewConfiguration(func(target any) error {
		return json.Unmarshal([]byte(testConfiguration), target)
	})
	if err != nil {
		b.Fatal(err)
	}
	oi, err := New(Options{Configuration: configuration, Pipeline: directPipeline{}, Platform: "python"})
	if err != nil {
		b.Fatal(err)
	}
	oi.setWorkload(&testWorkload{invoke: func(context.Context, *core.Event) (*core.Response, error) {
		return &core.Response{StatusCode: http.StatusOK, Body: benchReply}, nil
	}})
	return oi
}

func benchValues() []float32 {
	values := make([]float32, benchElements)
	for i := range values {
		values[i] = float32(i%1000) / 1000
	}
	return values
}

func BenchmarkRESTToFunction(b *testing.B) {
	oi := benchInterface(b)
	data, _ := json.Marshal(benchValues())
	body := `{"id":"bench","inputs":[{"name":"input","datatype":"FP32","shape":[1,3,224,224],"data":` + string(data) + `}]}`
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for b.Loop() {
		recorder := httptest.NewRecorder()
		oi.handleModelInfer(recorder, httptest.NewRequest(http.MethodPost, "/v2/models/test-model/infer", strings.NewReader(body)))
		if recorder.Code != http.StatusOK {
			b.Fatal(recorder.Body.String())
		}
	}
}

func BenchmarkGRPCRawToFunction(b *testing.B) {
	server := &grpcInferenceServer{trigger: benchInterface(b)}
	raw := make([]byte, 0, 4*benchElements)
	for _, value := range benchValues() {
		raw = append(raw, byte(math.Float32bits(value)), byte(math.Float32bits(value)>>8),
			byte(math.Float32bits(value)>>16), byte(math.Float32bits(value)>>24))
	}
	request := &pb.ModelInferRequest{
		ModelName:        "test-model",
		Inputs:           []*pb.ModelInferRequest_InferInputTensor{{Name: "input", Datatype: "FP32", Shape: []int64{1, 3, 224, 224}}},
		RawInputContents: [][]byte{raw},
	}
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := server.ModelInfer(context.Background(), request); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkGRPCTypedToFunction(b *testing.B) {
	server := &grpcInferenceServer{trigger: benchInterface(b)}
	request := &pb.ModelInferRequest{
		ModelName: "test-model",
		Inputs: []*pb.ModelInferRequest_InferInputTensor{{
			Name: "input", Datatype: "FP32", Shape: []int64{1, 3, 224, 224}, Contents: &pb.InferTensorContents{Fp32Contents: benchValues()},
		}},
	}
	b.SetBytes(4 * benchElements)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := server.ModelInfer(context.Background(), request); err != nil {
			b.Fatal(err)
		}
	}
}
