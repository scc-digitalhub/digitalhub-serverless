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
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	inference "github.com/scc-digitalhub/digitalhub-serverless/pkg/proto/inference/v2"
)

// The openinference and extproc interfaces in front of a Python function, as
// a container runs them.

func dial(t *testing.T, port int) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient(fmt.Sprintf("127.0.0.1:%d", port), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func startInference(t *testing.T) (g *gateway, restURL string, grpcPort int) {
	t.Helper()
	restPort, grpcPort := freePort(t), freePort(t)
	g = start(t, fmt.Sprintf(`
version: 1
name: e2e-inference
workload: {kind: python, handler: "e2e_interfaces:double", workers: 1}
interfaces:
  - kind: openinference
    rest_port: %d
    grpc_port: %d
    model_name: doubler
    model_version: "3"
    input_tensors: [{name: input, datatype: FP32, shape: [1, 3]}]
    output_tensors: [{name: output, datatype: FP32, shape: [1, 3]}]
health: {address: "127.0.0.1:HEALTH_PORT"}
`, restPort, grpcPort))
	g.waitReady()
	return g, fmt.Sprintf("http://127.0.0.1:%d", restPort), grpcPort
}

func postJSON(t *testing.T, url, body string) (int, http.Header, map[string]any) {
	t.Helper()
	response, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(response.Body)
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("POST %s: answer is not JSON: %q", url, data)
	}
	return response.StatusCode, response.Header, decoded
}

func TestOpenInferenceOverREST(t *testing.T) {
	g, restURL, _ := startInference(t)

	for _, path := range []string{"/v2/health/live", "/v2/health/ready", "/v2/models/doubler/ready"} {
		response, err := http.Get(restURL + path)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", path, response.StatusCode)
		}
	}

	response, err := http.Get(restURL + "/v2/models/doubler")
	if err != nil {
		t.Fatal(err)
	}
	var metadata struct {
		Name     string   `json:"name"`
		Versions []string `json:"versions"`
		Platform string   `json:"platform"`
		Inputs   []struct {
			Name     string  `json:"name"`
			Datatype string  `json:"datatype"`
			Shape    []int64 `json:"shape"`
		} `json:"inputs"`
	}
	json.NewDecoder(response.Body).Decode(&metadata) // nolint: errcheck
	response.Body.Close()
	if metadata.Name != "doubler" || len(metadata.Versions) != 1 || metadata.Versions[0] != "3" ||
		len(metadata.Inputs) != 1 || metadata.Inputs[0].Name != "input" || metadata.Inputs[0].Datatype != "FP32" {
		t.Errorf("Model metadata = %+v", metadata)
	}
	if metadata.Platform != "python" {
		t.Errorf("Platform = %q, want the kind of the workload", metadata.Platform)
	}

	code, _, answer := postJSON(t, restURL+"/v2/models/doubler/infer",
		`{"id": "r1", "inputs": [{"name": "input", "datatype": "FP32", "shape": [1, 3], "data": [1, 2.5, 3]}]}`)
	if code != http.StatusOK {
		t.Fatalf("Inference = %d %v", code, answer)
	}
	outputs, _ := answer["outputs"].([]any)
	if answer["id"] != "r1" || answer["model_name"] != "doubler" || answer["model_version"] != "3" || len(outputs) != 1 {
		t.Fatalf("Inference answer = %v", answer)
	}
	if data := fmt.Sprint(outputs[0].(map[string]any)["data"]); data != "[2 5 6]" {
		t.Errorf("Output data = %s, want [2 5 6]", data)
	}

	// what the interface refuses never reaches the function
	code, _, answer = postJSON(t, restURL+"/v2/models/doubler/infer",
		`{"inputs": [{"name": "input", "datatype": "FP32", "shape": [1, 3], "data": [1, 2, 3, 4]}]}`)
	if code != http.StatusBadRequest {
		t.Errorf("Inference with more data than the shape holds = %d %v, want 400", code, answer)
	}
	code, _, _ = postJSON(t, restURL+"/v2/models/other/infer",
		`{"inputs": [{"name": "input", "datatype": "FP32", "shape": [1, 3], "data": [1, 2, 3]}]}`)
	if code != http.StatusNotFound {
		t.Errorf("Inference on another model = %d, want 404", code)
	}

	// a function that fails is an error of the function, not of the gateway
	code, header, answer := postJSON(t, restURL+"/v2/models/doubler/infer",
		`{"inputs": [{"name": "input", "datatype": "FP32", "shape": [1, 3], "data": [-1, 2, 3]}]}`)
	if code != http.StatusInternalServerError || header.Get("X-DH-Gateway-Error") != "" {
		t.Errorf("Failed inference = %d %v (X-DH-Gateway-Error %q), want 500 of the function",
			code, answer, header.Get("X-DH-Gateway-Error"))
	}

	g.cmd.Process.Signal(syscall.SIGTERM) // nolint: errcheck
	if code := g.exit(30 * time.Second); code != 0 {
		t.Errorf("Exit code = %d, want 0", code)
	}
}

func TestOpenInferenceOverGRPC(t *testing.T) {
	_, _, grpcPort := startInference(t)
	client := inference.NewGRPCInferenceServiceClient(dial(t, grpcPort))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if ready, err := client.ServerReady(ctx, &inference.ServerReadyRequest{}); err != nil || !ready.GetReady() {
		t.Fatalf("ServerReady = %v, %v", ready, err)
	}
	metadata, err := client.ModelMetadata(ctx, &inference.ModelMetadataRequest{Name: "doubler"})
	if err != nil || metadata.GetName() != "doubler" || len(metadata.GetInputs()) != 1 || len(metadata.GetOutputs()) != 1 {
		t.Fatalf("ModelMetadata = %v, %v", metadata, err)
	}

	// typed contents
	answer, err := client.ModelInfer(ctx, &inference.ModelInferRequest{
		ModelName: "doubler", Id: "g1",
		Inputs: []*inference.ModelInferRequest_InferInputTensor{{
			Name: "input", Datatype: "FP32", Shape: []int64{1, 3},
			Contents: &inference.InferTensorContents{Fp32Contents: []float32{1, 2.5, 3}},
		}},
	})
	if err != nil {
		t.Fatalf("ModelInfer: %v", err)
	}
	if answer.GetId() != "g1" || answer.GetModelName() != "doubler" || len(answer.GetOutputs()) != 1 {
		t.Fatalf("ModelInfer answer = %v", answer)
	}
	if got := outputValues(t, answer); fmt.Sprint(got) != "[2 5 6]" {
		t.Errorf("Output = %v, want [2 5 6]", got)
	}

	// raw contents
	var raw []byte
	for _, value := range []float32{4, 5, 6} {
		raw = appendFP32(raw, value)
	}
	answer, err = client.ModelInfer(ctx, &inference.ModelInferRequest{
		ModelName:        "doubler",
		Inputs:           []*inference.ModelInferRequest_InferInputTensor{{Name: "input", Datatype: "FP32", Shape: []int64{1, 3}}},
		RawInputContents: [][]byte{raw},
	})
	if err != nil {
		t.Fatalf("ModelInfer with raw contents: %v", err)
	}
	if got := outputValues(t, answer); fmt.Sprint(got) != "[8 10 12]" {
		t.Errorf("Output = %v, want [8 10 12]", got)
	}

	// refused by the interface, and failed by the function
	_, err = client.ModelInfer(ctx, &inference.ModelInferRequest{
		ModelName: "doubler",
		Inputs: []*inference.ModelInferRequest_InferInputTensor{{
			Name: "input", Datatype: "FP32", Shape: []int64{1, 3},
			Contents: &inference.InferTensorContents{IntContents: []int32{1, 2, 3}},
		}},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("ModelInfer with contents of another datatype: %v, want InvalidArgument", err)
	}
	_, err = client.ModelInfer(ctx, &inference.ModelInferRequest{
		ModelName: "doubler",
		Inputs: []*inference.ModelInferRequest_InferInputTensor{{
			Name: "input", Datatype: "FP32", Shape: []int64{1, 3},
			Contents: &inference.InferTensorContents{Fp32Contents: []float32{-1, 0, 0}},
		}},
	})
	if err == nil || status.Code(err) == codes.InvalidArgument || status.Code(err) == codes.Unavailable {
		t.Errorf("ModelInfer that the function fails: %v, want an error of the function", err)
	}
}

// outputValues reads the FP32 output of an answer, in whichever form it came.
func outputValues(t *testing.T, answer *inference.ModelInferResponse) []float32 {
	t.Helper()
	if values := answer.GetOutputs()[0].GetContents().GetFp32Contents(); len(values) > 0 {
		return values
	}
	if len(answer.GetRawOutputContents()) != 1 {
		t.Fatalf("Answer has no output contents: %v", answer)
	}
	return fp32Values(answer.GetRawOutputContents()[0])
}

// fp32Values unpacks the raw contents of an FP32 tensor.
func fp32Values(raw []byte) []float32 {
	values := make([]float32, len(raw)/4)
	for index := range values {
		values[index] = math.Float32frombits(binary.LittleEndian.Uint32(raw[4*index:]))
	}
	return values
}

// appendFP32 packs one more element of an FP32 tensor.
func appendFP32(raw []byte, value float32) []byte {
	return binary.LittleEndian.AppendUint32(raw, math.Float32bits(value))
}

func envoyHeaders(pairs ...string) *corev3.HeaderMap {
	headers := &corev3.HeaderMap{}
	for index := 0; index+1 < len(pairs); index += 2 {
		headers.Headers = append(headers.Headers, &corev3.HeaderValue{Key: pairs[index], RawValue: []byte(pairs[index+1])})
	}
	return headers
}

// exchange is one HTTP exchange as Envoy presents it to an external processor.
type exchange struct {
	t      *testing.T
	stream extprocv3.ExternalProcessor_ProcessClient
}

func (e *exchange) send(request *extprocv3.ProcessingRequest) *extprocv3.ProcessingResponse {
	e.t.Helper()
	if err := e.stream.Send(request); err != nil {
		e.t.Fatalf("Send: %v", err)
	}
	response, err := e.stream.Recv()
	if err != nil {
		e.t.Fatalf("Recv: %v", err)
	}
	return response
}

func startGuard(t *testing.T, kind string) (*gateway, extprocv3.ExternalProcessorClient) {
	t.Helper()
	port := freePort(t)
	g := start(t, fmt.Sprintf(`
version: 1
name: e2e-guard
workload: {kind: python, handler: "e2e_interfaces:guard", workers: 1}
interfaces:
  - {kind: extproc, name: guard, type: %s, port: %d}
health: {address: "127.0.0.1:HEALTH_PORT"}
`, kind, port))
	g.waitReady()
	return g, extprocv3.NewExternalProcessorClient(dial(t, port))
}

func TestExtProcWrapsAnExchange(t *testing.T) {
	g, client := startGuard(t, "wrapprocessor")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream, err := client.Process(ctx)
	if err != nil {
		t.Fatal(err)
	}
	e := &exchange{t: t, stream: stream}

	// request: headers, then the body, which the function changes
	response := e.send(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_RequestHeaders{
		RequestHeaders: &extprocv3.HttpHeaders{Headers: envoyHeaders(
			":method", "POST", ":path", "/chat?lang=it", ":scheme", "http", ":authority", "example.test",
			"content-type", "text/plain", "content-length", "5", "x-user", "ada", "x-request-id", "req-1"),
		},
	}})
	if response.GetRequestHeaders() == nil {
		t.Fatalf("Answer to the request headers = %v", response)
	}
	response = e.send(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_RequestBody{
		RequestBody: &extprocv3.HttpBody{Body: []byte("hello"), EndOfStream: true},
	}})
	if body := response.GetRequestBody().GetResponse().GetBodyMutation().GetBody(); string(body) != "hello - preprocessed by ada" {
		t.Fatalf("Request body after the function = %q (%v)", body, response)
	}

	// response: headers, then the body
	response = e.send(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_ResponseHeaders{
		ResponseHeaders: &extprocv3.HttpHeaders{Headers: envoyHeaders(
			":status", "200", "content-type", "text/plain", "content-length", "5")},
	}})
	if response.GetResponseHeaders() == nil {
		t.Fatalf("Answer to the response headers = %v", response)
	}
	response = e.send(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_ResponseBody{
		ResponseBody: &extprocv3.HttpBody{Body: []byte("world"), EndOfStream: true},
	}})
	if body := response.GetResponseBody().GetResponse().GetBodyMutation().GetBody(); string(body) != "world - postprocessed" {
		t.Fatalf("Response body after the function = %q (%v)", body, response)
	}
	stream.CloseSend() // nolint: errcheck

	g.cmd.Process.Signal(syscall.SIGTERM) // nolint: errcheck
	if code := g.exit(30 * time.Second); code != 0 {
		t.Errorf("Exit code = %d, want 0", code)
	}
}

func TestExtProcFunctionRefusesARequest(t *testing.T) {
	_, client := startGuard(t, "preprocessor")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream, err := client.Process(ctx)
	if err != nil {
		t.Fatal(err)
	}
	e := &exchange{t: t, stream: stream}

	e.send(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_RequestHeaders{
		RequestHeaders: &extprocv3.HttpHeaders{Headers: envoyHeaders(
			":method", "POST", ":path", "/chat", "content-type", "text/plain", "content-length", "9")},
	}})
	response := e.send(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_RequestBody{
		RequestBody: &extprocv3.HttpBody{Body: []byte("forbidden"), EndOfStream: true},
	}})
	immediate := response.GetImmediateResponse()
	if immediate == nil {
		t.Fatalf("Answer = %v, want an immediate response", response)
	}
	if int(immediate.GetStatus().GetCode()) != http.StatusForbidden || !bytes.Equal(immediate.GetBody(), []byte("blocked by the guard")) {
		t.Errorf("Immediate response = %d %q, want 403 and the text of the function", immediate.GetStatus().GetCode(), immediate.GetBody())
	}
}

func TestValidateChecksInterfaceAttributes(t *testing.T) {
	path := t.TempDir() + "/dh-gateway.yaml"
	config := `
version: 1
workload: {kind: python, handler: "e2e_interfaces:guard"}
interfaces:
  - {kind: extproc, type: preprocessor}
`
	if err := os.WriteFile(path, []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	code, output := runCommand(t, "validate", "--config", path)
	if code != 125 || !strings.Contains(output, "port is required") {
		t.Errorf("validate = %d %q, want 125 and the missing port", code, output)
	}
}
