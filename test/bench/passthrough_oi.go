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
	"net"
	"net/http"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	inference "github.com/scc-digitalhub/digitalhub-serverless/pkg/proto/inference/v2"
	"github.com/scc-digitalhub/digitalhub-serverless/test/harness"
)

// mockModel is a model server that does no inference: it reads a request and
// answers 1000 scores at once. What is measured in front of it is the cost of
// carrying an image-sized tensor through the gateway.
type mockModel struct {
	inference.UnimplementedGRPCInferenceServiceServer
	scores []byte // 1000 FP32, raw
	rest   []byte // the same answer in the JSON form
}

func newMockModel() *mockModel {
	scores := make([]float32, 1000)
	raw := make([]byte, 4*len(scores))
	for index := range scores {
		scores[index] = float32(index) / 1000
		binary.LittleEndian.PutUint32(raw[4*index:], math.Float32bits(scores[index]))
	}
	rest, _ := json.Marshal(map[string]any{
		"model_name": "bench", "model_version": "1", "id": "bench",
		"outputs": []any{map[string]any{"name": "output", "datatype": "FP32", "shape": []int{1, 1000}, "data": scores}},
	})
	return &mockModel{scores: raw, rest: rest}
}

func (m *mockModel) ServerReady(context.Context, *inference.ServerReadyRequest) (*inference.ServerReadyResponse, error) {
	return &inference.ServerReadyResponse{Ready: true}, nil
}

func (m *mockModel) ModelInfer(_ context.Context, request *inference.ModelInferRequest) (*inference.ModelInferResponse, error) {
	return &inference.ModelInferResponse{
		ModelName: request.GetModelName(), ModelVersion: request.GetModelVersion(), Id: request.GetId(),
		Outputs:           []*inference.ModelInferResponse_InferOutputTensor{{Name: "output", Datatype: "FP32", Shape: []int64{1, 1000}}},
		RawOutputContents: [][]byte{m.scores},
	}, nil
}

func (m *mockModel) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	if strings.HasSuffix(request.URL.Path, "/ready") {
		w.WriteHeader(http.StatusOK)
		return
	}
	io.Copy(io.Discard, request.Body) // nolint: errcheck
	w.Header().Set("Content-Type", "application/json")
	w.Write(m.rest) // nolint: errcheck
}

// passthroughInference measures the openinference interface in front of a
// model server: one image-sized tensor in, 1000 scores out.
func (r *runner) passthroughInference(overGRPC bool) ScenarioResult {
	name, protocol := "pt-openinference-rest", "REST, tensor as JSON"
	if overGRPC {
		name, protocol = "pt-openinference-grpc", "gRPC, tensor as raw bytes"
	}
	result := ScenarioResult{
		Name:        name,
		Description: "openinference pass-through: FP32 1×3×224×224 to a model server that answers 1000 scores without inference; " + protocol,
		Concurrency: 8,
	}
	model := newMockModel()
	restServer, restURL, err := localServer(model)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	defer restServer.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		result.Error = err.Error()
		return result
	}
	grpcServer := grpc.NewServer(grpc.MaxRecvMsgSize(64 << 20))
	inference.RegisterGRPCInferenceServiceServer(grpcServer, model)
	go grpcServer.Serve(listener) // nolint: errcheck
	defer grpcServer.Stop()

	front, err := r.passthrough(name, harness.Passthrough{Interface: "openinference", UpstreamHTTP: restURL, UpstreamGRPC: listener.Addr().String()})
	if err != nil {
		result.Error = err.Error()
		return result
	}
	defer front.Stop()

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
		conn, err := grpc.NewClient(front.GRPC, grpc.WithTransportCredentials(insecure.NewCredentials()),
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
			"id":     "bench",
			"inputs": []any{map[string]any{"name": "input", "datatype": "FP32", "shape": tensorShape, "data": values}},
		})
		if err != nil {
			result.Error = err.Error()
			return result
		}
		result.BodyBytes = len(body)
		client := newClient(result.Concurrency)
		inferURL := front.HTTP + "/v2/models/bench/infer"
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
	if !request() {
		result.Error = fmt.Sprintf("the first inference request failed\n%s", front.Log(20))
		return result
	}
	pgid, hasGroup := front.ProcessGroup()
	r.closedLoop(&result, result.Concurrency, pgid, hasGroup, request)
	return result
}
