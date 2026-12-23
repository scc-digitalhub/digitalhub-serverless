// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	inference "github.com/scc-digitalhub/digitalhub-serverless/pkg/proto/inference/v2"
)

// The TVM tests serve compiled models with the TVM workload, inside the
// gateway. They need a gateway built with the tvm tag and the models:
//
//	DH_TEST_GATEWAY        the gateway, built with -tags tvm against the TVM
//	                       runtime libraries, with its TVM version and commit
//	DH_TEST_TVM_MODEL_DIR  the directory testdata/tvm/compile_model.py wrote
func tvmModel(t *testing.T, name string) string {
	t.Helper()
	modelDir := os.Getenv("DH_TEST_TVM_MODEL_DIR")
	if modelDir == "" || os.Getenv("DH_TEST_GATEWAY") == "" {
		t.Skip("DH_TEST_GATEWAY and DH_TEST_TVM_MODEL_DIR are not set")
	}
	return filepath.Join(modelDir, name)
}

func TestTVMModelOverOpenInference(t *testing.T) {
	modelDir := tvmModel(t, "tiny")
	restPort, grpcPort := freePort(t), freePort(t)
	g := start(t, fmt.Sprintf(`
version: 1
name: e2e-tvm
workload: {kind: tvm, modelDir: %q, numThreads: 1, workers: 2}
interfaces:
  - {kind: openinference, rest_port: %d, grpc_port: %d, model_name: tiny}
health: {address: "127.0.0.1:HEALTH_PORT"}
`, modelDir, restPort, grpcPort))
	g.waitReady()
	restURL := fmt.Sprintf("http://127.0.0.1:%d", restPort)
	client := inference.NewGRPCInferenceServiceClient(dial(t, grpcPort))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// the tensors of the model are those of its metadata, not of the configuration
	metadata, err := client.ModelMetadata(ctx, &inference.ModelMetadataRequest{Name: "tiny"})
	if err != nil {
		t.Fatalf("ModelMetadata: %v", err)
	}
	if len(metadata.GetInputs()) != 1 || metadata.GetInputs()[0].GetName() != "x" || metadata.GetInputs()[0].GetDatatype() != "FP32" ||
		len(metadata.GetOutputs()) != 2 || metadata.GetOutputs()[0].GetName() != "y" || metadata.GetOutputs()[1].GetName() != "s" {
		t.Fatalf("Model metadata = %v", metadata)
	}

	// REST: JSON in, JSON out
	code, _, answer := postJSON(t, restURL+"/v2/models/tiny/infer",
		`{"id": "t1", "inputs": [{"name": "x", "datatype": "FP32", "shape": [1, 4], "data": [1, 2, 3, 4]}]}`)
	if code != http.StatusOK {
		t.Fatalf("Inference over REST = %d %v", code, answer)
	}
	outputs, _ := answer["outputs"].([]any)
	if answer["id"] != "t1" || answer["model_name"] != "tiny" || len(outputs) != 2 {
		t.Fatalf("Answer over REST = %v", answer)
	}
	if y := fmt.Sprint(outputs[0].(map[string]any)["data"]); y != "[3 5 7 9]" {
		t.Errorf("y over REST = %s, want [3 5 7 9]", y)
	}
	if s := fmt.Sprint(outputs[1].(map[string]any)["data"]); s != "[10]" {
		t.Errorf("s over REST = %s, want [10]", s)
	}
	code, _, answer = postJSON(t, restURL+"/v2/models/tiny/infer",
		`{"inputs": [{"name": "x", "datatype": "FP32", "shape": [1, 3], "data": [1, 2, 3]}]}`)
	if code != http.StatusBadRequest {
		t.Errorf("Inference with the wrong shape over REST = %d %v, want 400", code, answer)
	}

	// gRPC with raw contents: raw in, raw out
	request := func(values ...float32) *inference.ModelInferRequest {
		raw := make([]byte, 0, 4*len(values))
		for _, value := range values {
			raw = appendFP32(raw, value)
		}
		return &inference.ModelInferRequest{
			ModelName:        "tiny",
			Inputs:           []*inference.ModelInferRequest_InferInputTensor{{Name: "x", Datatype: "FP32", Shape: []int64{1, int64(len(values))}}},
			RawInputContents: [][]byte{raw},
		}
	}
	response, err := client.ModelInfer(ctx, request(1, 2, 3, 4))
	if err != nil {
		t.Fatalf("ModelInfer with raw contents: %v", err)
	}
	if len(response.GetRawOutputContents()) != 2 || fmt.Sprint(fp32Values(response.GetRawOutputContents()[0])) != "[3 5 7 9]" ||
		fmt.Sprint(fp32Values(response.GetRawOutputContents()[1])) != "[10]" {
		t.Errorf("Answer to raw contents = %v", response)
	}

	// gRPC with typed contents: typed out
	response, err = client.ModelInfer(ctx, &inference.ModelInferRequest{
		ModelName: "tiny",
		Inputs: []*inference.ModelInferRequest_InferInputTensor{{
			Name: "x", Datatype: "FP32", Shape: []int64{1, 4},
			Contents: &inference.InferTensorContents{Fp32Contents: []float32{0.5, 0, -1, 2}},
		}},
	})
	if err != nil {
		t.Fatalf("ModelInfer with typed contents: %v", err)
	}
	if y := fmt.Sprint(response.GetOutputs()[0].GetContents().GetFp32Contents()); y != "[2 1 -1 5]" {
		t.Errorf("y for typed contents = %s, want [2 1 -1 5]", y)
	}
	if _, err := client.ModelInfer(ctx, request(1, 2, 3)); status.Code(err) != codes.InvalidArgument {
		t.Errorf("ModelInfer with the wrong shape: %v, want InvalidArgument", err)
	}

	// each copy of the model runs one inference at a time: more calls than copies queue
	var wg sync.WaitGroup
	failures := make(chan string, 32)
	for index := 0; index < 32; index++ {
		wg.Add(1)
		go func(base float32) {
			defer wg.Done()
			response, err := client.ModelInfer(ctx, request(base, base, base, base))
			if err != nil {
				failures <- err.Error()
				return
			}
			want := fmt.Sprint([]float32{2*base + 1, 2*base + 1, 2*base + 1, 2*base + 1})
			if got := fmt.Sprint(fp32Values(response.GetRawOutputContents()[0])); got != want {
				failures <- fmt.Sprintf("y for %v = %s, want %s", base, got, want)
			}
		}(float32(index))
	}
	wg.Wait()
	close(failures)
	for failure := range failures {
		t.Error(failure)
	}

	g.cmd.Process.Signal(syscall.SIGTERM) // nolint: errcheck
	if code := g.exit(30 * time.Second); code != 0 {
		t.Errorf("Exit code = %d, want 0", code)
	}
}

// TestTVMModelOfEveryDatatype serves a model with an input and an output of
// each datatype a model can have; each output is its input plus one. The
// tensors cross the cgo binding to the Relax VM and back in every datatype.
func TestTVMModelOfEveryDatatype(t *testing.T) {
	modelDir := tvmModel(t, "datatypes")
	restPort, grpcPort := freePort(t), freePort(t)
	g := start(t, fmt.Sprintf(`
version: 1
name: e2e-tvm-datatypes
workload: {kind: tvm, modelDir: %q, numThreads: 1}
interfaces:
  - {kind: openinference, rest_port: %d, grpc_port: %d, model_name: datatypes}
health: {address: "127.0.0.1:HEALTH_PORT"}
`, modelDir, restPort, grpcPort))
	g.waitReady()
	restURL := fmt.Sprintf("http://127.0.0.1:%d/v2/models/datatypes", restPort)
	client := inference.NewGRPCInferenceServiceClient(dial(t, grpcPort))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	f32 := func(value float32) uint64 { return uint64(math.Float32bits(value)) }
	cases := []struct {
		datatype, name   string
		width            int
		in, out          []uint64 // the two elements, by their bits
		inJSON, outJSON  string
		contents, wanted *inference.InferTensorContents
	}{
		{"INT8", "int8", 1, []uint64{0x80, 126}, []uint64{0x81, 127}, `[-128,126]`, `[-127,127]`,
			&inference.InferTensorContents{IntContents: []int32{-128, 126}}, &inference.InferTensorContents{IntContents: []int32{-127, 127}}},
		{"INT16", "int16", 2, []uint64{0x8000, 32766}, []uint64{0x8001, 32767}, `[-32768,32766]`, `[-32767,32767]`,
			&inference.InferTensorContents{IntContents: []int32{-32768, 32766}}, &inference.InferTensorContents{IntContents: []int32{-32767, 32767}}},
		{"INT32", "int32", 4, []uint64{0x80000000, 2147483646}, []uint64{0x80000001, 2147483647}, `[-2147483648,2147483646]`, `[-2147483647,2147483647]`,
			&inference.InferTensorContents{IntContents: []int32{math.MinInt32, 2147483646}}, &inference.InferTensorContents{IntContents: []int32{-2147483647, math.MaxInt32}}},
		{"INT64", "int64", 8, []uint64{0x8000000000000000, 9007199254740992}, []uint64{0x8000000000000001, 9007199254740993},
			`[-9223372036854775808,9007199254740992]`, `[-9223372036854775807,9007199254740993]`,
			&inference.InferTensorContents{Int64Contents: []int64{math.MinInt64, 9007199254740992}},
			&inference.InferTensorContents{Int64Contents: []int64{-9223372036854775807, 9007199254740993}}},
		{"UINT8", "uint8", 1, []uint64{0, 254}, []uint64{1, 255}, `[0,254]`, `[1,255]`,
			&inference.InferTensorContents{UintContents: []uint32{0, 254}}, &inference.InferTensorContents{UintContents: []uint32{1, 255}}},
		{"UINT16", "uint16", 2, []uint64{0, 65534}, []uint64{1, 65535}, `[0,65534]`, `[1,65535]`,
			&inference.InferTensorContents{UintContents: []uint32{0, 65534}}, &inference.InferTensorContents{UintContents: []uint32{1, 65535}}},
		{"UINT32", "uint32", 4, []uint64{0, 4294967294}, []uint64{1, 4294967295}, `[0,4294967294]`, `[1,4294967295]`,
			&inference.InferTensorContents{UintContents: []uint32{0, 4294967294}}, &inference.InferTensorContents{UintContents: []uint32{1, math.MaxUint32}}},
		{"UINT64", "uint64", 8, []uint64{9007199254740992, 18446744073709551614}, []uint64{9007199254740993, 18446744073709551615},
			`[9007199254740992,18446744073709551614]`, `[9007199254740993,18446744073709551615]`,
			&inference.InferTensorContents{Uint64Contents: []uint64{9007199254740992, 18446744073709551614}},
			&inference.InferTensorContents{Uint64Contents: []uint64{9007199254740993, math.MaxUint64}}},
		{"FP32", "float32", 4, []uint64{f32(1.5), f32(-2.25)}, []uint64{f32(2.5), f32(-1.25)}, `[1.5,-2.25]`, `[2.5,-1.25]`,
			&inference.InferTensorContents{Fp32Contents: []float32{1.5, -2.25}}, &inference.InferTensorContents{Fp32Contents: []float32{2.5, -1.25}}},
		{"FP64", "float64", 8, []uint64{math.Float64bits(0.5), math.Float64bits(-1e300)}, []uint64{math.Float64bits(1.5), math.Float64bits(-1e300)},
			`[0.5,-1e300]`, `[1.5,-1e+300]`,
			&inference.InferTensorContents{Fp64Contents: []float64{0.5, -1e300}}, &inference.InferTensorContents{Fp64Contents: []float64{1.5, -1e300}}},
	}

	// the tensors of the model, in the names of the protocol
	metadata, err := client.ModelMetadata(ctx, &inference.ModelMetadataRequest{Name: "datatypes"})
	if err != nil || len(metadata.GetInputs()) != len(cases) || len(metadata.GetOutputs()) != len(cases) {
		t.Fatalf("ModelMetadata = %v, %v", metadata, err)
	}
	for i, tc := range cases {
		if input, output := metadata.GetInputs()[i], metadata.GetOutputs()[i]; input.GetName() != "in_"+tc.name || input.GetDatatype() != tc.datatype ||
			output.GetName() != "out_"+tc.name || output.GetDatatype() != tc.datatype || fmt.Sprint(input.GetShape()) != "[2]" {
			t.Errorf("Metadata of %s = %v and %v", tc.datatype, input, output)
		}
	}

	rawRequest := func() *inference.ModelInferRequest {
		request := &inference.ModelInferRequest{ModelName: "datatypes"}
		for _, tc := range cases {
			request.Inputs = append(request.Inputs, &inference.ModelInferRequest_InferInputTensor{Name: "in_" + tc.name, Datatype: tc.datatype, Shape: []int64{2}})
			request.RawInputContents = append(request.RawInputContents, leBytes(tc.width, tc.in...))
		}
		return request
	}
	t.Run("gRPC raw", func(t *testing.T) {
		response, err := client.ModelInfer(ctx, rawRequest())
		if err != nil {
			t.Fatalf("ModelInfer: %v", err)
		}
		for i, tc := range cases {
			output := response.GetOutputs()[i]
			if output.GetName() != "out_"+tc.name || output.GetDatatype() != tc.datatype || fmt.Sprint(output.GetShape()) != "[2]" {
				t.Errorf("Output %d = %v", i, output)
			}
			if want := leBytes(tc.width, tc.out...); !bytes.Equal(response.GetRawOutputContents()[i], want) {
				t.Errorf("%s = %x, want %x", tc.datatype, response.GetRawOutputContents()[i], want)
			}
		}
	})
	t.Run("gRPC typed, inputs in another order", func(t *testing.T) {
		request := &inference.ModelInferRequest{ModelName: "datatypes"}
		for i := len(cases) - 1; i >= 0; i-- {
			// named after the inputs of the model, so the order does not matter
			request.Inputs = append(request.Inputs, &inference.ModelInferRequest_InferInputTensor{
				Name: "in_" + cases[i].name, Datatype: cases[i].datatype, Shape: []int64{2}, Contents: cases[i].contents,
			})
		}
		response, err := client.ModelInfer(ctx, request)
		if err != nil {
			t.Fatalf("ModelInfer: %v", err)
		}
		for i, tc := range cases {
			if !proto.Equal(response.GetOutputs()[i].GetContents(), tc.wanted) {
				t.Errorf("%s = %v, want %v", tc.datatype, response.GetOutputs()[i].GetContents(), tc.wanted)
			}
		}
	})
	restInfer := func(body string) (int, string) {
		response, err := http.Post(restURL+"/infer", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST: %v", err)
		}
		defer response.Body.Close()
		data, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(data)
	}
	restBody := func(change func(index int, datatype, data string) (string, string)) string {
		inputs := []string{}
		for i, tc := range cases {
			datatype, data := tc.datatype, tc.inJSON
			if change != nil {
				datatype, data = change(i, datatype, data)
			}
			inputs = append(inputs, fmt.Sprintf(`{"name":"in_%s","datatype":%q,"shape":[2],"data":%s}`, tc.name, datatype, data))
		}
		return `{"id":"rest","inputs":[` + strings.Join(inputs, ",") + `]}`
	}
	t.Run("REST", func(t *testing.T) {
		code, text := restInfer(restBody(nil))
		if code != http.StatusOK {
			t.Fatalf("Inference = %d %s", code, text)
		}
		for _, tc := range cases {
			want := fmt.Sprintf(`{"name":"out_%s","shape":[2],"datatype":%q,"data":%s}`, tc.name, tc.datatype, tc.outJSON)
			if !strings.Contains(text, want) {
				t.Errorf("The answer has no %s in %s", want, text)
			}
		}
	})
	t.Run("what the model does not take", func(t *testing.T) {
		for name, change := range map[string]func(int, string, string) (string, string){
			"another datatype": func(i int, datatype, data string) (string, string) {
				if i == 0 {
					return "INT16", data
				}
				return datatype, data
			},
			"a value outside the datatype": func(i int, datatype, data string) (string, string) {
				if i == 4 {
					return datatype, `[0,256]`
				}
				return datatype, data
			},
			"a value that is not finite": func(i int, datatype, data string) (string, string) {
				if i == 8 {
					return datatype, `[1.5,"NaN"]`
				}
				return datatype, data
			},
			"a float too large for its datatype": func(i int, datatype, data string) (string, string) {
				if i == 8 {
					return datatype, `[1.5,1e39]`
				}
				return datatype, data
			},
			"a datatype no model has": func(i int, datatype, data string) (string, string) {
				if i == 0 {
					return "BOOL", `[true,false]`
				}
				return datatype, data
			},
		} {
			code, text := restInfer(restBody(change))
			if code != http.StatusBadRequest || !strings.Contains(text, `"error"`) {
				t.Errorf("%s over REST = %d %s, want 400", name, code, text)
			}
		}
		request := rawRequest()
		request.RawInputContents[9] = leBytes(8, math.Float64bits(1), 0x7ff8000000000000)
		if _, err := client.ModelInfer(ctx, request); status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "must be finite") {
			t.Errorf("NaN over gRPC: %v, want InvalidArgument", err)
		}
		request = rawRequest()
		request.Inputs = request.Inputs[:9]
		request.RawInputContents = request.RawInputContents[:9]
		if _, err := client.ModelInfer(ctx, request); status.Code(err) != codes.InvalidArgument {
			t.Errorf("Nine inputs for a model of ten: %v, want InvalidArgument", err)
		}
		// and the model still serves
		if _, err := client.ModelInfer(ctx, rawRequest()); err != nil {
			t.Errorf("ModelInfer after the refused requests: %v", err)
		}
	})
}
