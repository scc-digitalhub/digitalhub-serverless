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
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/extproc/extproctest"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/openai/openaitest"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/openinference"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/obs"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline/pipelinetest"
	pb "github.com/scc-digitalhub/digitalhub-serverless/pkg/proto/inference/v2"
)

// These tests run the gateway in front of a server: one it starts itself,
// in its own container as it were, and one that something else runs.

// serveUpstream makes the test executable the server of these tests. Its
// environment says what it is:
//
//	DH_TEST_UPSTREAM        the address to serve HTTP at, or unix:///path
//	DH_TEST_UPSTREAM_KIND   openai (default): the scripted OpenAI server
//	                        openinference: a model server, REST there and gRPC at DH_TEST_UPSTREAM_GRPC
//	                        extproc: an external processor of Envoy, gRPC at DH_TEST_UPSTREAM
//	DH_TEST_UPSTREAM_DELAY  how long it takes to start listening, as "300ms"
//	DH_TEST_UPSTREAM_LOADS  how long, after it listens, its model is not listed
//
// GET /exit?code=N makes it exit with that status; SIGTERM makes it exit
// with 0 after writing "upstream terminated".
func serveUpstream() {
	address := os.Getenv("DH_TEST_UPSTREAM")
	if delay, err := time.ParseDuration(os.Getenv("DH_TEST_UPSTREAM_DELAY")); err == nil {
		time.Sleep(delay)
	}
	terminated := make(chan os.Signal, 1)
	signal.Notify(terminated, syscall.SIGTERM)
	go func() {
		<-terminated
		fmt.Println("upstream terminated")
		os.Exit(0)
	}()

	switch os.Getenv("DH_TEST_UPSTREAM_KIND") {
	case "openinference":
		serveModel(address, os.Getenv("DH_TEST_UPSTREAM_GRPC"))
		select {}
	case "extproc":
		// an external processor of Envoy, over gRPC only
		listener, err := net.Listen("tcp", address)
		if err != nil {
			fmt.Fprintln(os.Stderr, "upstream:", err)
			os.Exit(9)
		}
		extproctest.Serve(listener)
		select {}
	}

	loaded := time.Now()
	if loads, err := time.ParseDuration(os.Getenv("DH_TEST_UPSTREAM_LOADS")); err == nil {
		loaded = loaded.Add(loads)
	}
	mock := openaitest.New("mock-model")
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/exit":
			code, _ := strconv.Atoi(r.URL.Query().Get("code"))
			fmt.Fprint(w, "exiting")
			go func() {
				time.Sleep(50 * time.Millisecond)
				os.Exit(code)
			}()
		case r.URL.Path == "/env":
			fmt.Fprint(w, os.Getenv(r.URL.Query().Get("name")))
		case strings.HasSuffix(r.URL.Path, "/models") && time.Now().Before(loaded):
			fmt.Fprint(w, `{"object":"list","data":[]}`) // the model is still loading
		default:
			mock.ServeHTTP(w, r)
		}
	})
	network := "tcp"
	if path, isSocket := strings.CutPrefix(address, "unix://"); isSocket {
		network, address = "unix", path
	}
	listener, err := net.Listen(network, address)
	if err != nil {
		fmt.Fprintln(os.Stderr, "upstream:", err)
		os.Exit(9)
	}
	http.Serve(listener, handler) // nolint: errcheck
}

// serveModel serves the Open Inference protocol, REST and gRPC, with a model
// "resnet" that gives its inputs back as outputs.
func serveModel(rest, grpcAddress string) {
	_, restPort, _ := net.SplitHostPort(rest)
	_, grpcPort, _ := net.SplitHostPort(grpcAddress)
	configuration, err := openinference.NewConfiguration(func(target any) error {
		return json.Unmarshal(fmt.Appendf(nil, `{"model_name": "resnet", "model_version": "3", "rest_port": %s, "grpc_port": %s}`, restPort, grpcPort), target)
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "upstream:", err)
		os.Exit(9)
	}
	model := pipelinetest.Func(func(_ context.Context, _ pipeline.Call, ev *core.Event) (*core.Response, error) {
		var request struct {
			ID     string           `json:"id"`
			Inputs []map[string]any `json:"inputs"`
		}
		json.Unmarshal(ev.Body, &request) // nolint: errcheck
		for _, input := range request.Inputs {
			input["name"] = fmt.Sprintf("out_%v", input["name"])
		}
		body, _ := json.Marshal(map[string]any{"model_name": "resnet", "model_version": "3", "id": request.ID, "outputs": request.Inputs})
		return &core.Response{StatusCode: 200, ContentType: "application/json", Body: body}, nil
	})
	server, err := openinference.New(openinference.Options{Configuration: configuration, Pipeline: model, Platform: "test"})
	if err == nil {
		err = server.Start()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "upstream:", err)
		os.Exit(9)
	}
}

// self is the command that runs the test executable as an upstream server.
func self(t *testing.T) string {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return executable
}

func (g *gateway) post(path, body string, headers ...string) (int, http.Header, string) {
	g.t.Helper()
	request, _ := http.NewRequest(http.MethodPost, g.URL+path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	for index := 0; index+1 < len(headers); index += 2 {
		request.Header.Set(headers[index], headers[index+1])
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		g.t.Fatalf("POST %s: %v", path, err)
	}
	defer response.Body.Close()
	answer, _ := io.ReadAll(response.Body)
	return response.StatusCode, response.Header, string(answer)
}

func (g *gateway) gate(name string) obs.GateStatus {
	_, status := g.status("/ready")
	for _, gate := range status.Gates {
		if gate.Name == name {
			return gate
		}
	}
	return obs.GateStatus{}
}

const chatRequest = `{"model": "mock-model", "messages": [{"role": "user", "content": "one two three"}], "max_tokens": 4}`

func TestAManagedOpenAIServer(t *testing.T) {
	upstream := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	config := fmt.Sprintf(`
version: 1
name: llm
workload:
  kind: server
  command: [%q]
  http: http://%s
  readiness:
    httpGet: /health
    models: [mock-model]
    warmup:
      path: /v1/chat/completions
      body: {model: mock-model, messages: [{role: user, content: ping}], max_tokens: 1}
    period: 50ms
interfaces:
  - {kind: openai, port: HTTP_PORT}
health: {address: "127.0.0.1:HEALTH_PORT"}
log: {accessLog: true}
`, self(t), upstream)
	g := launch(t, config, "DH_TEST_UPSTREAM="+upstream, "DH_TEST_UPSTREAM_DELAY=300ms", "DH_TEST_UPSTREAM_LOADS=500ms", "UPSTREAM_SETTING=from the gateway")

	// While the engine loads: not ready, the gate says what is missing, and
	// the port of the interface is closed.
	deadline := time.Now().Add(10 * time.Second)
	sawLoading := false
	for !sawLoading && time.Now().Before(deadline) {
		if gate := g.gate(obs.GateInitialized); gate.State == obs.GatePending && strings.Contains(gate.Detail, "not listed: mock-model") {
			sawLoading = true
			if _, err := http.Get(g.URL + "/v1/models"); err == nil {
				t.Error("The interface answers while the model is still loading")
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !sawLoading {
		t.Errorf("The initialized gate never said the model was not listed: %+v", g.gate(obs.GateInitialized))
	}
	g.waitReady()
	_, status := g.status("/ready")
	states := map[string]obs.GateState{}
	for _, gate := range status.Gates {
		states[gate.Name] = gate.State
	}
	if states[obs.GateStarted] != obs.GatePassed || states[obs.GateInitialized] != obs.GatePassed || states[obs.GateWarm] != obs.GatePassed || states[obs.GatePrepared] != obs.GateSkipped {
		t.Errorf("Gates: %v", states)
	}

	// a chat, whole and as a stream
	code, _, body := g.post("/v1/chat/completions", chatRequest)
	if code != 200 || !strings.Contains(body, `"content":"t0 t1 t2 t3"`) || !strings.Contains(body, `"prompt_tokens":3`) {
		t.Errorf("Chat: %d %s", code, body)
	}
	code, headers, body := g.post("/v1/chat/completions", strings.Replace(chatRequest, "{", `{"stream": true, `, 1))
	if code != 200 || headers.Get("Content-Type") != "text/event-stream" || !strings.HasSuffix(body, "data: [DONE]\n\n") || strings.Count(body, "data: ") != 7 {
		t.Errorf("Chat stream: %d %q", code, body)
	}
	// the engine has the environment of the gateway
	if _, _, value := g.get("/env?name=UPSTREAM_SETTING"); value != "from the gateway" {
		t.Errorf("The engine sees UPSTREAM_SETTING=%q", value)
	}
	// each call is in the access log with its operation, and no body
	log := g.log.String()
	if !strings.Contains(log, `"operation":"chat"`) || strings.Contains(log, "one two three") {
		t.Errorf("Access log: %s", log)
	}

	// SIGTERM: the gateway stops the engine, which has time to end well
	g.cmd.Process.Signal(syscall.SIGTERM) // nolint: errcheck
	if code := g.exit(15 * time.Second); code != 0 {
		t.Errorf("Exit code %d after SIGTERM", code)
	}
	if !strings.Contains(g.log.String(), "upstream terminated") {
		t.Error("The engine was not asked to terminate")
	}
	if _, err := net.DialTimeout("tcp", upstream, time.Second); err == nil {
		t.Error("The engine is still listening after the gateway exited")
	}
}

func TestTheExitOfAManagedServerIsTheGateways(t *testing.T) {
	upstream := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	config := fmt.Sprintf(`
version: 1
workload: {kind: server, command: [%q], http: "http://%s", readiness: {period: 50ms}}
interfaces: [{kind: http, port: HTTP_PORT}]
health: {address: "127.0.0.1:HEALTH_PORT"}
`, self(t), upstream)
	g := launch(t, config, "DH_TEST_UPSTREAM="+upstream)
	g.waitReady()
	if code, _, body := g.get("/exit?code=7"); code != 200 || body != "exiting" {
		t.Fatalf("Got %d %q", code, body)
	}
	if code := g.exit(15 * time.Second); code != 7 {
		t.Errorf("The gateway exited with %d, the engine with 7", code)
	}

	// an engine that never comes up
	missing := fmt.Sprintf(`
version: 1
workload: {kind: server, command: ["/bin/sh", "-c", "exit 3"], http: "http://%s"}
interfaces: [{kind: http, port: HTTP_PORT}]
health: {address: "127.0.0.1:HEALTH_PORT"}
`, upstream)
	g = launch(t, missing)
	if code := g.exit(15 * time.Second); code != 3 {
		t.Errorf("The gateway exited with %d, the engine with 3", code)
	}

	// one that is not ready in the time it is given
	slow := fmt.Sprintf(`
version: 1
workload: {kind: server, command: [%q], http: "http://%s", initTimeout: 300ms, readiness: {httpGet: /health, period: 50ms}}
interfaces: [{kind: http, port: HTTP_PORT}]
health: {address: "127.0.0.1:HEALTH_PORT"}
`, self(t), upstream)
	g = launch(t, slow, "DH_TEST_UPSTREAM="+upstream, "DH_TEST_UPSTREAM_DELAY=5s")
	if code := g.exit(15 * time.Second); code != core.ExitStart || !strings.Contains(g.log.String(), "not ready in time") {
		t.Errorf("The gateway exited with %d: %s", code, g.log.String())
	}
}

func TestAManagedServerRestartedInPlace(t *testing.T) {
	upstream := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	config := fmt.Sprintf(`
version: 1
workload: {kind: server, command: [%q], http: "http://%s", restart: always, readiness: {httpGet: /health, period: 50ms}}
interfaces: [{kind: http, port: HTTP_PORT}]
health: {address: "127.0.0.1:HEALTH_PORT"}
`, self(t), upstream)
	g := launch(t, config, "DH_TEST_UPSTREAM="+upstream)
	g.waitReady()
	g.get("/exit?code=7")
	deadline := time.Now().Add(10 * time.Second)
	sawNotReady := false
	for !sawNotReady && time.Now().Before(deadline) {
		code, _ := g.status("/ready")
		sawNotReady = code == http.StatusServiceUnavailable
		time.Sleep(10 * time.Millisecond)
	}
	if !sawNotReady {
		t.Error("The gateway stayed ready while its engine was gone")
	}
	// a call meanwhile is the gateway's to fail
	if code, headers, _ := g.get("/v1/models"); code != http.StatusBadGateway || headers.Get(core.GatewayErrorHeader) != "upstream" {
		t.Errorf("A call while the engine is gone: %d %q", code, headers.Get(core.GatewayErrorHeader))
	}
	g.waitReady()
	if code, _, body := g.get("/v1/models"); code != 200 || !strings.Contains(body, "mock-model") {
		t.Errorf("After the restart: %d %s", code, body)
	}
	// liveness never failed, and the gateway is the same process
	if code, _ := g.status("/live"); code != http.StatusOK {
		t.Errorf("/live answers %d", code)
	}
	select {
	case <-g.done:
		t.Error("The gateway exited with its engine")
	default:
	}
}

// external starts the test executable as a server that the gateway does not
// manage, as another container of the pod would be.
func external(t *testing.T, address string, env ...string) func() {
	t.Helper()
	command := exec.Command(self(t))
	command.Env = append(append(os.Environ(), "DH_TEST_UPSTREAM="+address), env...)
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			command.Process.Kill() // nolint: errcheck
			command.Wait()         // nolint: errcheck
		}
	}
	t.Cleanup(stop)
	return stop
}

func TestAnExternalServerInTheSamePod(t *testing.T) {
	upstream := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	config := fmt.Sprintf(`
version: 1
workload:
  kind: server
  http: http://%s
  readiness: {httpGet: /health, period: 50ms, failureThreshold: 2}
interfaces:
  - {kind: openai, port: HTTP_PORT}
health: {address: "127.0.0.1:HEALTH_PORT"}
`, upstream)
	// the gateway starts first: it waits for the other container
	g := launch(t, config)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if gate := g.gate(obs.GateStarted); gate.State == obs.GatePending && strings.Contains(gate.Detail, "connection refused") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if gate := g.gate(obs.GateStarted); gate.State != obs.GatePending {
		t.Errorf("The started gate while the server is not there: %+v", gate)
	}
	if code, _ := g.status("/live"); code != http.StatusOK {
		t.Errorf("/live answers %d while the gateway waits", code)
	}

	stop := external(t, upstream)
	g.waitReady()
	if code, _, body := g.post("/v1/chat/completions", chatRequest); code != 200 || !strings.Contains(body, "t0 t1 t2 t3") {
		t.Errorf("Chat: %d %s", code, body)
	}

	// The other container restarts. The gateway does not: it is not ready
	// meanwhile, fails the calls itself, and is ready again afterwards.
	stop()
	code, headers, body := g.post("/v1/chat/completions", chatRequest)
	if code != http.StatusBadGateway || headers.Get(core.GatewayErrorHeader) != "upstream" || !strings.Contains(body, `"code":"gateway_upstream"`) {
		t.Errorf("A call while the server is gone: %d %q %s", code, headers.Get(core.GatewayErrorHeader), body)
	}
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if code, _ := g.status("/ready"); code == http.StatusServiceUnavailable {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if code, status := g.status("/ready"); code != http.StatusServiceUnavailable || status.Phase != "not ready" {
		t.Errorf("/ready while the server is gone: %d %+v", code, status)
	}
	if code, _ := g.status("/live"); code != http.StatusOK {
		t.Errorf("/live answers %d: the gateway must not be restarted for its neighbour", code)
	}
	if code, _ := g.status("/startup"); code != http.StatusOK {
		t.Errorf("/startup answers %d after the gateway had started", code)
	}

	external(t, upstream)
	g.waitReady()
	if code, _, body := g.post("/v1/chat/completions", chatRequest); code != 200 || !strings.Contains(body, "t0 t1 t2 t3") {
		t.Errorf("Chat after the restart: %d %s", code, body)
	}
	g.cmd.Process.Signal(syscall.SIGTERM) // nolint: errcheck
	if code := g.exit(15 * time.Second); code != 0 {
		t.Errorf("Exit code %d after SIGTERM", code)
	}
}

func TestAServerOnAUnixSocketOfASharedVolume(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "dh-e2e-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "engine.sock")
	external(t, "unix://"+socket)
	config := fmt.Sprintf(`
version: 1
workload: {kind: server, http: "unix://%s", readiness: {httpGet: /health, period: 50ms}}
interfaces: [{kind: http, port: HTTP_PORT, maxBodySize: 1Ki}]
health: {address: "127.0.0.1:HEALTH_PORT"}
`, socket)
	g := launch(t, config)
	g.waitReady()
	if code, _, body := g.post("/v1/chat/completions", chatRequest); code != 200 || !strings.Contains(body, "t0 t1 t2 t3") {
		t.Errorf("Chat: %d %s", code, body)
	}
	// the limit of the interface, on a body that is relayed and not held
	code, headers, _ := g.post("/v1/chat/completions", strings.Replace(chatRequest, "one two three", strings.Repeat("word ", 400), 1))
	if code != http.StatusRequestEntityTooLarge || headers.Get(core.GatewayErrorHeader) != "too_large" {
		t.Errorf("A body over the limit: %d %q", code, headers.Get(core.GatewayErrorHeader))
	}
}

func TestAnUpstreamFromTheEnvironment(t *testing.T) {
	if _, err := os.Stat("/etc/dh/dh-gateway.yaml"); err == nil {
		t.Skip("this machine has a configuration file at the default path")
	}
	upstream := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	external(t, upstream)
	g := launch(t, "", "DH_UPSTREAM=http://"+upstream)
	g.waitReady()
	if code, _, body := g.get("/v1/models"); code != 200 || !strings.Contains(body, "mock-model") {
		t.Errorf("Got %d %s", code, body)
	}
}

func TestAModelServerBehindTheGateway(t *testing.T) {
	rest, grpcUpstream := fmt.Sprintf("127.0.0.1:%d", freePort(t)), fmt.Sprintf("127.0.0.1:%d", freePort(t))
	grpcPort := freePort(t)
	config := fmt.Sprintf(`
version: 1
workload:
  kind: server
  command: [%q]
  http: http://%s
  grpc: %s
  readiness: {models: [resnet], period: 50ms}
interfaces:
  - {kind: openinference, rest_port: HTTP_PORT, grpc_port: %d, validate: true}
health: {address: "127.0.0.1:HEALTH_PORT"}
`, self(t), rest, grpcUpstream, grpcPort)
	g := launch(t, config, "DH_TEST_UPSTREAM="+rest, "DH_TEST_UPSTREAM_KIND=openinference", "DH_TEST_UPSTREAM_GRPC="+grpcUpstream)
	g.waitReady()

	infer := `{"id": "r1", "inputs": [{"name": "x", "datatype": "FP32", "shape": [1, 3], "data": [1.5, 2.5, 3.5]}]}`
	code, _, body := g.post("/v2/models/resnet/infer", infer)
	if code != 200 || !strings.Contains(body, `"name":"out_x"`) || !strings.Contains(body, `"model_name":"resnet"`) {
		t.Errorf("REST: %d %s", code, body)
	}
	// the metadata is the model server's own
	if code, _, body := g.get("/v2"); code != 200 || !strings.Contains(body, `"name":"digitalhub-serverless"`) {
		t.Errorf("Server metadata: %d %s", code, body)
	}
	// validate: the gateway refuses what the tensors of a request do not allow
	code, _, body = g.post("/v2/models/resnet/infer", strings.Replace(infer, "[1, 3]", "[2, 3]", 1))
	if code != 400 || !strings.Contains(body, "input[0]") {
		t.Errorf("An invalid request: %d %s", code, body)
	}

	conn, err := grpc.NewClient(fmt.Sprintf("passthrough:///127.0.0.1:%d", grpcPort), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	raw := make([]byte, 12)
	for index, value := range []float32{1.5, 2.5, 3.5} {
		binary.LittleEndian.PutUint32(raw[index*4:], math.Float32bits(value))
	}
	request := &pb.ModelInferRequest{
		ModelName: "resnet", Id: "r2",
		Inputs:           []*pb.ModelInferRequest_InferInputTensor{{Name: "x", Datatype: "FP32", Shape: []int64{1, 3}}},
		RawInputContents: [][]byte{raw},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := pb.NewGRPCInferenceServiceClient(conn)
	answer, err := client.ModelInfer(ctx, request)
	if err != nil || answer.GetOutputs()[0].GetName() != "out_x" || !bytes.Equal(answer.GetRawOutputContents()[0], raw) {
		t.Errorf("gRPC: %v, %v", answer, err)
	}
	request.Inputs[0].Shape = []int64{2, 3}
	if _, err := client.ModelInfer(ctx, request); status.Code(err) != codes.InvalidArgument {
		t.Errorf("An invalid call: %v", err)
	}
}

func TestConfigurationsOfAServerWorkload(t *testing.T) {
	valid, _ := filepath.Abs(filepath.Join("..", "..", "pkg", "config", "testdata", "valid"))
	for _, name := range []string{"openai-vllm.yaml", "openai-sidecar.yaml", "openinference-passthrough.yaml", "extproc-passthrough.yaml", "websocket-passthrough.yaml"} {
		if code, out := runCommand(t, "validate", "--config", filepath.Join(valid, name)); code != 0 {
			t.Errorf("%s: %d %s", name, code, out)
		}
	}
	for name, c := range map[string]struct{ config, want string }{
		"a remote address": {
			`workload: {kind: server, http: "http://model-server:8000"}` + "\ninterfaces: [{kind: openai}]",
			"not a loopback address or a Unix socket",
		},
		"http without an HTTP address": {
			`workload: {kind: server, grpc: "127.0.0.1:9001"}` + "\ninterfaces: [{kind: http}]",
			"the http interface relays HTTP to the workload, which has no workload.http",
		},
		"gRPC without a gRPC address": {
			`workload: {kind: server, http: "http://127.0.0.1:8085"}` + "\ninterfaces: [{kind: openinference}]",
			"set translate to true",
		},
		"models without a protocol that lists them": {
			`workload: {kind: server, http: "http://127.0.0.1:8085", readiness: {models: [m]}}` + "\ninterfaces: [{kind: http}]",
			"needs an openai or an openinference interface",
		},
		"translate with a function": {
			`workload: {kind: python, handler: "h:h"}` + "\ninterfaces: [{kind: openinference, translate: true}]",
			"translate and validate apply to a server workload",
		},
		"a kind of processor where the server is the processor": {
			`workload: {kind: server, grpc: "127.0.0.1:9001"}` + "\ninterfaces: [{kind: extproc, type: preprocessor, port: 5051}]",
			"type does not apply in front of a server workload",
		},
		"extproc without a gRPC address": {
			`workload: {kind: server, http: "http://127.0.0.1:8085"}` + "\ninterfaces: [{kind: extproc, port: 5051}]",
			"the extproc interface relays gRPC to the workload, which has no workload.grpc",
		},
		"websocket without an HTTP address": {
			`workload: {kind: server, grpc: "127.0.0.1:9001"}` + "\ninterfaces: [{kind: websocket, websocket_addr: \":9001\"}]",
			"the websocket interface relays the connections to the workload, which has no workload.http",
		},
		"the window of a function in front of a server": {
			`workload: {kind: server, http: "http://127.0.0.1:8085"}` + "\ninterfaces: [{kind: websocket, websocket_addr: \":9001\", is_stream: true}]",
			"is_stream shape the events of a function",
		},
		"a bound of clients in front of a server": {
			`workload: {kind: server, http: "http://127.0.0.1:8085"}` + "\ninterfaces: [{kind: websocket, websocket_addr: \":9001\", max_clients: 3}]",
			"workload.maxInFlight bounds them",
		},
	} {
		path := filepath.Join(t.TempDir(), "dh-gateway.yaml")
		os.WriteFile(path, []byte("version: 1\n"+c.config+"\n"), 0o644) // nolint: errcheck
		if code, out := runCommand(t, "validate", "--config", path); code != 125 || !strings.Contains(out, c.want) {
			t.Errorf("%s: %d %s", name, code, out)
		}
	}
	// a remote address that is allowed, and a gRPC port translated to REST
	for _, config := range []string{
		`workload: {kind: server, http: "http://model-server:8000", allowRemote: true}` + "\ninterfaces: [{kind: openai}]",
		`workload: {kind: server, http: "http://127.0.0.1:8085"}` + "\ninterfaces: [{kind: openinference, translate: true}]",
		`workload: {kind: server, grpc: "127.0.0.1:9001"}` + "\ninterfaces: [{kind: openinference, enable_rest: false}]",
	} {
		path := filepath.Join(t.TempDir(), "dh-gateway.yaml")
		os.WriteFile(path, []byte("version: 1\n"+config+"\n"), 0o644) // nolint: errcheck
		if code, out := runCommand(t, "validate", "--config", path); code != 0 {
			t.Errorf("%s: %d %s", config, code, out)
		}
	}
}
