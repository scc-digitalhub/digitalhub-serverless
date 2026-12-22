// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	inference "github.com/scc-digitalhub/digitalhub-serverless/pkg/proto/inference/v2"
	"github.com/scc-digitalhub/digitalhub-serverless/test/harness"
)

// tensorShape is the input of an image classifier: FP32, 1×3×224×224.
var tensorShape = []int64{1, 3, 224, 224}

const tensorElements = 3 * 224 * 224

// openInference sends an image-sized FP32 tensor to a Python function behind
// the Open Inference interface, over REST or gRPC, and gets 1000 scores back.
func (r *runner) openInference(overGRPC bool) ScenarioResult {
	name, protocol := "openinference-rest", "REST, tensor as JSON"
	if overGRPC {
		name, protocol = "openinference-grpc", "gRPC, tensor as raw bytes"
	}
	result := ScenarioResult{
		Name:        name,
		Description: "FP32 1×3×224×224 to a Python handler that answers 1000 scores; " + protocol,
		Workers:     2, Concurrency: 8,
	}
	restPort, err := harness.FreePort()
	if err != nil {
		result.Error = err.Error()
		return result
	}
	grpcPort, err := harness.FreePort()
	if err != nil {
		result.Error = err.Error()
		return result
	}
	instance, err := r.start(name, harness.Function{
		Handler: "bench_oi:handler", Kind: harness.KindOpenInference, Workers: 2,
		Attributes: map[string]any{
			"rest_port": restPort, "grpc_port": grpcPort, "enable_rest": true, "enable_grpc": true,
			"model_name": "bench", "model_version": "1",
			"input_tensors":  []any{map[string]any{"name": "input", "datatype": "FP32", "shape": tensorShape}},
			"output_tensors": []any{map[string]any{"name": "output", "datatype": "FP32", "shape": []int64{1, 1000}}},
		},
	})
	if err != nil {
		result.Error = err.Error()
		return result
	}
	defer instance.Stop()
	restURL := fmt.Sprintf("http://127.0.0.1:%d", restPort)
	if err := instance.WaitHTTP(restURL+"/v2/health/ready", 60*time.Second); err != nil {
		result.Error = err.Error() + "\n" + instance.LogTail(20)
		return result
	}

	values := make([]float32, tensorElements)
	for index := range values {
		values[index] = float32(index%1000) / 1000
	}

	var request func() bool
	if overGRPC {
		raw := make([]byte, 4*tensorElements)
		for index, value := range values {
			binary.LittleEndian.PutUint32(raw[4*index:], math.Float32bits(value))
		}
		result.BodyBytes = len(raw)
		conn, err := grpc.NewClient(fmt.Sprintf("127.0.0.1:%d", grpcPort),
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(64<<20), grpc.MaxCallSendMsgSize(64<<20)))
		if err != nil {
			result.Error = err.Error()
			return result
		}
		defer conn.Close()
		client := inference.NewGRPCInferenceServiceClient(conn)
		message := &inference.ModelInferRequest{
			ModelName: "bench", ModelVersion: "1", Id: "bench",
			Inputs:           []*inference.ModelInferRequest_InferInputTensor{{Name: "input", Datatype: "FP32", Shape: tensorShape}},
			RawInputContents: [][]byte{raw},
		}
		request = func() bool {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			response, err := client.ModelInfer(ctx, message)
			return err == nil && len(response.GetOutputs()) == 1
		}
	} else {
		body, err := json.Marshal(map[string]any{
			"id": "bench",
			"inputs": []any{map[string]any{
				"name": "input", "datatype": "FP32", "shape": tensorShape, "data": values,
			}},
		})
		if err != nil {
			result.Error = err.Error()
			return result
		}
		result.BodyBytes = len(body)
		client := newClient(result.Concurrency)
		inferURL := restURL + "/v2/models/bench/infer"
		request = func() bool {
			response, err := client.Post(inferURL, "application/json", bytes.NewReader(body))
			if err != nil {
				return false
			}
			defer response.Body.Close()
			answer, err := io.ReadAll(response.Body)
			return err == nil && response.StatusCode == http.StatusOK && bytes.Contains(answer, []byte(`"outputs"`))
		}
	}

	// one call outside the measurement, to report a clear error if the setup is wrong
	if !request() {
		result.Error = "the first inference request failed\n" + instance.LogTail(20)
		return result
	}
	r.closedLoop(&result, result.Concurrency, instance.ProcessGroup(), true, request)
	if result.Error != "" {
		result.Error += "\n" + instance.LogTail(20)
	}
	return result
}
