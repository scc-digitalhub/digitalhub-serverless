// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	epb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/gorilla/websocket"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/obs"
)

// The workers of these tests are the sample worker of test/worker, which the
// test executable runs when it is started with DH_SAMPLE_WORKER: a worker of
// the protocol that has nothing of Python.

func described(t *testing.T, body string) map[string]any {
	t.Helper()
	var seen map[string]any
	if err := json.Unmarshal([]byte(body), &seen); err != nil {
		t.Fatalf("Not a description of an event: %q", body)
	}
	return seen
}

func TestAWorkerThatIsNotPython(t *testing.T) {
	config := fmt.Sprintf(`
version: 1
workload:
  kind: worker
  command: [%q]
  workers: 2
interfaces:
  - {kind: http, port: HTTP_PORT}
health: {address: "127.0.0.1:HEALTH_PORT"}
`, self(t))
	g := launch(t, config, "DH_SAMPLE_WORKER=fd", "DH_SAMPLE_WORKER_CONCURRENCY=2", "DH_SAMPLE_WORKER_INIT_DELAY=300ms")
	g.waitReady()
	for _, name := range []string{obs.GateStarted, obs.GateInitialized, obs.GateListening} {
		if gate := g.gate(name); gate.State != obs.GatePassed {
			t.Errorf("Gate %s: %+v", name, gate)
		}
	}

	// an event as the worker was given it, and its body as it was sent
	code, _, body := g.post("/items/7?colour=blue", `{"a": 1}`, "X-Custom", "v")
	seen := described(t, body)
	if code != 200 || seen["kind"] != "http" || seen["method"] != "POST" || seen["path"] != "/items/7" || seen["content_type"] != "application/json" ||
		seen["body_length"] != float64(8) || fmt.Sprint(seen["fields"]) != "map[colour:blue]" || seen["headers"].(map[string]any)["X-Custom"] != "v" {
		t.Errorf("The event: %d %v", code, seen)
	}
	binary := string([]byte{0, 1, 2, 0xff, 0xfe})
	if code, headers, body := g.post("/echo", binary, "Content-Type", "application/octet-stream"); code != 200 || body != binary || headers.Get("X-Conformance") != "echo" {
		t.Errorf("Echo: %d %q %v", code, body, headers)
	}
	// a stream, a status of its own, a failure
	if code, _, body := g.get("/stream?count=3"); code != 200 || body != "chunk-0\nchunk-1\nchunk-2\n" {
		t.Errorf("Stream: %d %q", code, body)
	}
	if code, headers, _ := g.get("/status?code=418"); code != 418 || headers.Get("X-Code") != "418" {
		t.Errorf("Status: %d %v", code, headers)
	}
	if code, _, body := g.get("/fail"); code != 500 || !strings.Contains(body, "conformance failure") {
		t.Errorf("Failure: %d %q", code, body)
	}
	// two workers that take two events each: four at the same time
	began := time.Now()
	done := make(chan int, 4)
	for range 4 {
		go func() {
			code, _, _ := g.get("/sleep?ms=400")
			done <- code
		}()
	}
	for range 4 {
		if code := <-done; code != 200 {
			t.Errorf("A concurrent call: %d", code)
		}
	}
	if elapsed := time.Since(began); elapsed > 750*time.Millisecond {
		t.Errorf("Four calls of 400 ms took %s", elapsed)
	}

	g.cmd.Process.Signal(syscall.SIGTERM) // nolint: errcheck
	if code := g.exit(15 * time.Second); code != 0 {
		t.Errorf("Exit code %d after SIGTERM", code)
	}
}

func TestAWorkerThatCannotInitialiseEndsTheGateway(t *testing.T) {
	config := fmt.Sprintf(`
version: 1
workload: {kind: worker, command: [%q]}
interfaces:
  - {kind: http, port: HTTP_PORT}
health: {address: "127.0.0.1:HEALTH_PORT"}
`, self(t))
	g := launch(t, config, "DH_SAMPLE_WORKER=fd", "DH_SAMPLE_WORKER_INIT_FAILS=1")
	if code := g.exit(15 * time.Second); code != core.ExitInitFailed {
		t.Errorf("Exit code %d", code)
	}
	if log := g.log.String(); !strings.Contains(log, "the sample worker was told to fail") {
		t.Errorf("The log does not say why:\n%s", log)
	}
}

// listeningWorker starts a sample worker that listens at address, as another
// container of the pod would, and returns its process.
func listeningWorker(t *testing.T, address string, env ...string) *exec.Cmd {
	t.Helper()
	command := exec.Command(self(t))
	command.Env = append(append(os.Environ(), "DH_SAMPLE_WORKER="+address), env...)
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		command.Process.Kill() // nolint: errcheck
		command.Wait()         // nolint: errcheck
	})
	return command
}

func TestAnExternalWorkerInTheSamePod(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "dh-e2e-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	address := "unix://" + filepath.Join(dir, "worker.sock")
	config := fmt.Sprintf(`
version: 1
workload: {kind: worker, address: %q}
interfaces:
  - {kind: http, port: HTTP_PORT}
health: {address: "127.0.0.1:HEALTH_PORT"}
`, address)
	// the gateway starts first: it waits for the other container
	g := launch(t, config)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if gate := g.gate(obs.GateStarted); gate.State == obs.GatePending && strings.Contains(gate.Detail, "connecting to "+address) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if gate := g.gate(obs.GateStarted); gate.State != obs.GatePending || !strings.Contains(gate.Detail, "connecting to "+address) {
		t.Errorf("The started gate while the worker is not there: %+v", gate)
	}
	if code, _ := g.status("/live"); code != http.StatusOK {
		t.Errorf("/live answers %d while the gateway waits", code)
	}

	worker := listeningWorker(t, address)
	g.waitReady()
	if gate := g.gate(obs.GateStarted); gate.State != obs.GatePassed || gate.Detail != "connected to "+address {
		t.Errorf("The started gate: %+v", gate)
	}
	if code, _, body := g.post("/echo", "to the worker"); code != 200 || body != "to the worker" {
		t.Errorf("Echo: %d %q", code, body)
	}

	// The other container restarts. The gateway does not: it is not ready
	// meanwhile, fails the calls itself, and is ready again afterwards.
	worker.Process.Kill() // nolint: errcheck
	worker.Wait()         // nolint: errcheck
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if code, _ := g.status("/ready"); code == http.StatusServiceUnavailable {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if code, status := g.status("/ready"); code != http.StatusServiceUnavailable || status.Phase != "not ready" {
		t.Errorf("/ready while the worker is gone: %d %+v", code, status)
	}
	if gate := g.gate(obs.GateStarted); gate.State != obs.GateFailed {
		t.Errorf("The started gate while the worker is gone: %+v", gate)
	}
	if code, _ := g.status("/live"); code != http.StatusOK {
		t.Errorf("/live answers %d: the gateway must not be restarted for its neighbour", code)
	}
	// it comes back taking four events at a time, where it took one
	again := listeningWorker(t, address, "DH_SAMPLE_WORKER_CONCURRENCY=4")
	g.waitReady()
	if code, _, body := g.post("/echo", "after the restart"); code != 200 || body != "after the restart" {
		t.Errorf("Echo after the restart: %d %q", code, body)
	}
	if gate := g.gate(obs.GateStarted); gate.State != obs.GatePassed || gate.Detail != "connected to "+address {
		t.Errorf("The started gate after the restart: %+v", gate)
	}
	// and is used for what it takes now, not for what it took at the start
	began := time.Now()
	done := make(chan int, 4)
	for range 4 {
		go func() {
			code, _, _ := g.get("/sleep?ms=500")
			done <- code
		}()
	}
	for range 4 {
		if code := <-done; code != 200 {
			t.Errorf("A concurrent call: %d", code)
		}
	}
	if elapsed := time.Since(began); elapsed > 1200*time.Millisecond {
		t.Errorf("Four calls of 500 ms took %s on a worker that takes four at a time", elapsed)
	}

	// the gateway stops, and leaves the worker to whoever runs it
	g.cmd.Process.Signal(syscall.SIGTERM) // nolint: errcheck
	if code := g.exit(15 * time.Second); code != 0 {
		t.Errorf("Exit code %d after SIGTERM", code)
	}
	time.Sleep(100 * time.Millisecond)
	if syscall.Kill(again.Process.Pid, 0) != nil {
		t.Error("The worker went with the gateway")
	}
}

func TestAnExternalWorkerThatNeverComes(t *testing.T) {
	config := `
version: 1
workload: {kind: worker, address: "tcp://127.0.0.1:1", initTimeout: 400ms}
interfaces:
  - {kind: http, port: HTTP_PORT}
health: {address: "127.0.0.1:HEALTH_PORT"}
`
	g := launch(t, config)
	if code := g.exit(15 * time.Second); code != core.ExitStart {
		t.Errorf("Exit code %d", code)
	}
	if log := g.log.String(); !strings.Contains(log, "the worker was not ready in time") || !strings.Contains(log, "connection refused") {
		t.Errorf("The log does not say why:\n%s", log)
	}
}

func TestConfigurationsOfAWorkerWorkload(t *testing.T) {
	valid, _ := filepath.Abs(filepath.Join("..", "..", "pkg", "config", "testdata", "valid"))
	for _, name := range []string{"worker-managed.yaml", "websocket.yaml"} {
		if code, out := runCommand(t, "validate", "--config", filepath.Join(valid, name)); code != 0 {
			t.Errorf("%s: %d %s", name, code, out)
		}
	}
	for name, c := range map[string]struct{ config, want string }{
		"a remote address": {
			`workload: {kind: worker, address: "tcp://worker.default.svc:7000"}`,
			"the worker protocol is not authenticated and not encrypted",
		},
		"several connections to one worker": {
			`workload: {kind: worker, address: "unix:///run/worker.sock", workers: 2}`,
			"a worker at workload.address is reached on one connection",
		},
		"a relative socket": {
			`workload: {kind: worker, address: "unix://worker.sock"}`,
			"must be absolute",
		},
		"a socket that is a directory": {
			`workload: {kind: worker, address: "unix:///run/dh/"}`,
			"names a file",
		},
		"a port that is not one": {
			`workload: {kind: worker, address: "tcp://127.0.0.1:99999"}`,
			"a number from 1 to 65535",
		},
		"a restart policy for a worker the gateway does not start": {
			`workload: {kind: worker, address: "unix:///run/worker.sock", restart: never}`,
			"a worker at workload.address is not the gateway's to restart",
		},
		"neither a command nor an address": {
			`workload: {kind: worker}`,
			"/workload",
		},
	} {
		path := filepath.Join(t.TempDir(), "dh-gateway.yaml")
		os.WriteFile(path, []byte("version: 1\n"+c.config+"\ninterfaces: [{kind: http}]\n"), 0o644) // nolint: errcheck
		if code, out := runCommand(t, "validate", "--config", path); code != 125 || !strings.Contains(out, c.want) {
			t.Errorf("%s: %d %s", name, code, out)
		}
	}
	path := filepath.Join(t.TempDir(), "dh-gateway.yaml")
	os.WriteFile(path, []byte("version: 1\nworkload: {kind: worker, address: \"tcp://10.1.2.3:7000\", allowRemote: true}\ninterfaces: [{kind: http}]\n"), 0o644) // nolint: errcheck
	if code, out := runCommand(t, "validate", "--config", path); code != 0 {
		t.Errorf("A remote address that is allowed: %d %s", code, out)
	}
}

func TestAnExternalProcessorBehindTheGateway(t *testing.T) {
	upstream := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	port := freePort(t)
	config := fmt.Sprintf(`
version: 1
workload:
  kind: server
  command: [%q]
  grpc: %s
  readiness: {period: 50ms}
interfaces:
  - {kind: extproc, port: %d}
health: {address: "127.0.0.1:HEALTH_PORT"}
`, self(t), upstream, port)
	g := launch(t, config, "DH_TEST_UPSTREAM="+upstream, "DH_TEST_UPSTREAM_KIND=extproc", "DH_TEST_UPSTREAM_DELAY=300ms")
	g.waitReady()
	conn, err := grpc.NewClient(fmt.Sprintf("passthrough:///127.0.0.1:%d", port), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// what Envoy does: a stream for a request, a message for each phase
	stream, err := epb.NewExternalProcessorClient(conn).Process(ctx)
	if err != nil {
		t.Fatal(err)
	}
	headers := func(path string) *epb.ProcessingRequest {
		return &epb.ProcessingRequest{Request: &epb.ProcessingRequest_RequestHeaders{RequestHeaders: &epb.HttpHeaders{
			Headers: &corev3.HeaderMap{Headers: []*corev3.HeaderValue{{Key: ":path", RawValue: []byte(path)}}},
		}}}
	}
	stream.Send(headers("/items")) // nolint: errcheck
	answer, err := stream.Recv()
	if err != nil || len(answer.GetRequestHeaders().GetResponse().GetHeaderMutation().GetSetHeaders()) != 1 {
		t.Fatalf("The answer to the request headers: %v, %v", answer, err)
	}
	stream.Send(&epb.ProcessingRequest{Request: &epb.ProcessingRequest_RequestBody{RequestBody: &epb.HttpBody{Body: []byte("x"), EndOfStream: true}}}) // nolint: errcheck
	if answer, err := stream.Recv(); err != nil || answer.GetRequestBody() == nil {
		t.Fatalf("The answer to the request body: %v, %v", answer, err)
	}
	stream.CloseSend() // nolint: errcheck
	if _, err := stream.Recv(); err != io.EOF {
		t.Errorf("The stream ended with %v", err)
	}
	// a request the processor answers itself
	stream, _ = epb.NewExternalProcessorClient(conn).Process(ctx)
	stream.Send(headers("/deny")) // nolint: errcheck
	if answer, err := stream.Recv(); err != nil || string(answer.GetImmediateResponse().GetBody()) != "denied by the processor" {
		t.Errorf("The answer to a request that is denied: %v, %v", answer, err)
	}
	stream.CloseSend() // nolint: errcheck
	// the health of the processor is the processor's to answer
	if health, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{}); err != nil || health.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Errorf("Health: %v, %v", health, err)
	}

	g.cmd.Process.Signal(syscall.SIGTERM) // nolint: errcheck
	if code := g.exit(15 * time.Second); code != 0 {
		t.Errorf("Exit code %d after SIGTERM", code)
	}
	if !strings.Contains(g.log.String(), "upstream terminated") {
		t.Error("The gateway did not stop the processor it started")
	}
}

func TestAWebSocketServerBehindTheGateway(t *testing.T) {
	upstream := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	port := freePort(t)
	config := fmt.Sprintf(`
version: 1
workload:
  kind: server
  command: [%q]
  http: http://%s
  maxInFlight: 2
  queueTimeout: 100ms
  readiness: {period: 50ms}
interfaces:
  - {kind: websocket, websocket_addr: "127.0.0.1:%d"}
health: {address: "127.0.0.1:HEALTH_PORT"}
log: {accessLog: true}
`, self(t), upstream, port)
	g := launch(t, config, "DH_TEST_UPSTREAM="+upstream)
	g.waitReady()
	address := fmt.Sprintf("127.0.0.1:%d", port)

	conn, _, err := websocket.DefaultDialer.Dial("ws://"+address+"/v1/realtime?model=mock-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, created, err := conn.ReadMessage(); err != nil || !strings.Contains(string(created), "session.created") {
		t.Fatalf("The first message of the server: %q, %v", created, err)
	}
	for index := range 3 {
		conn.WriteMessage(websocket.TextMessage, fmt.Appendf(nil, `{"n":%d}`, index)) // nolint: errcheck
		if _, message, err := conn.ReadMessage(); err != nil || !strings.Contains(string(message), fmt.Sprintf(`"echo":{"n":%d}`, index)) {
			t.Fatalf("Got %q, %v", message, err)
		}
	}
	// a request that is no upgrade reaches the server like any other
	response, err := http.Get("http://" + address + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	listed, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 200 || !strings.Contains(string(listed), "mock-model") {
		t.Errorf("Models: %d %s", response.StatusCode, listed)
	}
	// connections are calls in flight: the workload takes two
	second, _, err := websocket.DefaultDialer.Dial("ws://"+address+"/v1/realtime", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, refused, err := websocket.DefaultDialer.Dial("ws://"+address+"/v1/realtime", nil); err == nil || refused == nil ||
		refused.StatusCode != http.StatusServiceUnavailable || refused.Header.Get(core.GatewayErrorHeader) != "busy" {
		t.Errorf("A third connection: %v, %v", refused, err)
	}
	second.Close()
	conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second)) // nolint: errcheck
	conn.ReadMessage()                                                                                                                     // nolint: errcheck
	conn.Close()

	g.cmd.Process.Signal(syscall.SIGTERM) // nolint: errcheck
	if code := g.exit(15 * time.Second); code != 0 {
		t.Errorf("Exit code %d after SIGTERM", code)
	}
	// the access log has the connection, as one call
	if log := g.log.String(); !strings.Contains(log, `"operation":"websocket"`) {
		t.Errorf("The access log has no line for the connection:\n%s", log)
	}
}

func TestAPythonFunctionInAnotherContainer(t *testing.T) {
	python := os.Getenv("DH_TEST_PYTHON")
	if python == "" {
		var err error
		if python, err = exec.LookPath("python3"); err != nil {
			t.Skip("no python3 on PATH")
		}
	}
	dir, err := os.MkdirTemp("/tmp", "dh-e2e-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	address := "unix://" + filepath.Join(dir, "worker.sock")
	functions, _ := filepath.Abs(filepath.Join("testdata", "functions"))
	packages, _ := filepath.Abs(filepath.Join("..", "..", "py"))

	// the function, as its own container runs it: the reference worker,
	// listening, with an initialisation that takes a while
	worker := exec.Command(python, "-u", "-m", "dhserverless.worker", "--handler", "e2e:handler", "--listen", address)
	worker.Env = append(os.Environ(), "PYTHONPATH="+functions+string(os.PathListSeparator)+packages, "E2E_INIT_SECONDS=0.5")
	if err := worker.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		worker.Wait() // nolint: errcheck
		close(exited)
	}()
	t.Cleanup(func() {
		select {
		case <-exited:
		default:
			worker.Process.Kill() // nolint: errcheck
			<-exited
		}
	})

	config := fmt.Sprintf(`
version: 1
workload: {kind: worker, address: %q}
interfaces:
  - {kind: http, port: HTTP_PORT}
health: {address: "127.0.0.1:HEALTH_PORT"}
`, address)
	g := launch(t, config)
	// while init_context runs, the readiness says so
	sawStage := false
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		gate := g.gate(obs.GateInitialized)
		if gate.State == obs.GatePassed {
			break
		}
		sawStage = sawStage || strings.Contains(gate.Detail, "init_context")
		time.Sleep(5 * time.Millisecond)
	}
	g.waitReady()
	if !sawStage {
		t.Error("The readiness never said that init_context was running")
	}
	if code, _, body := g.get("/"); code != 200 || body != "ok" {
		t.Errorf("A call: %d %q", code, body)
	}
	if code, _, body := g.get("/stream"); code != 200 || body != "part 0\npart 1\npart 2\n" {
		t.Errorf("A stream: %d %q", code, body)
	}
	payload := strings.Repeat("0123456789abcdef", 1<<16) // a megabyte
	if code, _, body := g.post("/big", payload, "Content-Type", "application/octet-stream"); code != 200 || body != payload {
		t.Errorf("A megabyte: %d, %d bytes", code, len(body))
	}

	// the gateway restarts, as after an update of its own: the function
	// stays loaded, and the gateway that comes next is ready at once
	g.cmd.Process.Signal(syscall.SIGTERM) // nolint: errcheck
	if code := g.exit(15 * time.Second); code != 0 {
		t.Errorf("Exit code %d after SIGTERM", code)
	}
	select {
	case <-exited:
		t.Fatal("The function went with the gateway")
	case <-time.After(100 * time.Millisecond):
	}
	began := time.Now()
	again := launch(t, config)
	again.waitReady()
	if elapsed := time.Since(began); elapsed > 450*time.Millisecond {
		t.Errorf("The second gateway was ready after %s: the function was initialised again", elapsed)
	}
	if code, _, body := again.get("/"); code != 200 || body != "ok" {
		t.Errorf("A call through the second gateway: %d %q", code, body)
	}

	// its container is stopped: the worker ends when it has nothing in flight
	worker.Process.Signal(syscall.SIGTERM) // nolint: errcheck
	select {
	case <-exited:
		if code := worker.ProcessState.ExitCode(); code != 0 {
			t.Errorf("The worker exited with status %d after SIGTERM", code)
		}
	case <-time.After(10 * time.Second):
		t.Error("The worker did not stop")
	}
}

func TestAFunctionThatBlocksItsLoopAndTheStallTimeout(t *testing.T) {
	// An async function that runs blocking code reads nothing meanwhile,
	// which is also what a frozen worker does. How long the gateway takes
	// it for busy, before it takes it for frozen, is the configuration's.
	for _, c := range []struct {
		stall    string
		survives bool
	}{
		{"300ms", false}, // shorter than the function blocks
		{"0s", true},     // never
	} {
		t.Run(c.stall, func(t *testing.T) {
			config := fmt.Sprintf(`
version: 1
workload: {kind: python, handler: "e2e:blocking", workers: 1, concurrency: 2, stallTimeout: %s}
interfaces:
  - {kind: http, port: HTTP_PORT, maxBodySize: 16Mi}
health: {address: "127.0.0.1:HEALTH_PORT"}
`, c.stall)
			g := start(t, config)
			g.waitReady()
			busy := make(chan int, 1)
			go func() {
				code, _, _ := g.get("/busy?seconds=1.5")
				busy <- code
			}()
			time.Sleep(300 * time.Millisecond)
			// another client sends megabytes, which wait to be written to the
			// worker, and leaves
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			request, _ := http.NewRequestWithContext(ctx, http.MethodPost, g.URL+"/large", strings.NewReader(strings.Repeat("x", 8<<20)))
			if response, err := http.DefaultClient.Do(request); err == nil {
				response.Body.Close()
				t.Error("The client that leaves was answered")
			}
			cancel()
			code := <-busy
			// the call is answered a moment before the gateway logs why:
			// the line is waited for, and its absence given a second
			restarted := false
			for wait := time.Now().Add(time.Second); !restarted && time.Now().Before(wait); time.Sleep(10 * time.Millisecond) {
				restarted = strings.Contains(g.log.String(), `"msg":"worker exited"`)
			}
			if c.survives && (code != 200 || restarted) {
				t.Errorf("The call in flight was answered %d; worker restarted: %v", code, restarted)
			}
			if !c.survives && (code != http.StatusBadGateway || !restarted) {
				t.Errorf("With a stall timeout shorter than the function blocks, the call in flight was answered %d; worker restarted: %v", code, restarted)
			}
		})
	}
}

func TestAPythonFunctionLoadedOnceForItsWorkers(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "loaded")
	config := `
version: 1
workload: {kind: python, handler: "e2e_preload:handler", workers: 3, preload: true}
interfaces:
  - {kind: http, port: HTTP_PORT}
health: {address: "127.0.0.1:HEALTH_PORT"}
`
	g := start(t, config, "E2E_PRELOAD_MARKER="+marker)
	g.waitReady()
	loads := func() int {
		data, _ := os.ReadFile(marker)
		return strings.Count(string(data), "loaded in")
	}
	if loads() != 1 {
		t.Errorf("The function was loaded %d times for three workers", loads())
	}
	// three workers answer, each a process of its own that did not load the
	// function itself
	pids, ids := map[float64]bool{}, map[any]bool{}
	var holder float64
	deadline := time.Now().Add(10 * time.Second)
	for len(pids) < 3 && time.Now().Before(deadline) {
		done := make(chan string, 6)
		for range 6 {
			go func() {
				_, _, body := g.get("/")
				done <- body
			}()
		}
		for range 6 {
			var seen map[string]any
			if err := json.Unmarshal([]byte(<-done), &seen); err != nil {
				continue
			}
			pid, _ := seen["pid"].(float64)
			holder, _ = seen["loaded_in"].(float64)
			if pid == holder || seen["forked_in"] != seen["pid"] || seen["model_bytes"] != float64(8<<20) {
				t.Fatalf("A worker says: %v", seen)
			}
			pids[pid], ids[seen["worker_id"]] = true, true
		}
	}
	if len(pids) != 3 || len(ids) != 3 {
		t.Fatalf("Workers seen: pids %v, ids %v", pids, ids)
	}

	// a worker that ends is replaced by a copy: the gateway stays ready with
	// the two others, and the function is not loaded again
	g.get("/exit")
	deadline = time.Now().Add(10 * time.Second)
	replaced := false
	for !replaced && time.Now().Before(deadline) {
		_, _, body := g.get("/")
		var seen map[string]any
		if json.Unmarshal([]byte(body), &seen) == nil {
			if pid, _ := seen["pid"].(float64); pid != 0 && !pids[pid] {
				replaced = true
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !replaced || loads() != 1 {
		t.Errorf("After a worker ended: replaced %v, the function loaded %d times", replaced, loads())
	}

	g.cmd.Process.Signal(syscall.SIGTERM) // nolint: errcheck
	if code := g.exit(15 * time.Second); code != 0 {
		t.Errorf("Exit code %d after SIGTERM", code)
	}
	// nothing is left: not the workers, not the process they came from
	time.Sleep(200 * time.Millisecond)
	for pid := range pids {
		if syscall.Kill(int(pid), 0) == nil {
			t.Errorf("Worker %d is still there", int(pid))
		}
	}
	if syscall.Kill(int(holder), 0) == nil {
		t.Errorf("The process that held the function, %d, is still there", int(holder))
	}
}

func TestAForkedWorkerThatEndsAndLeavesAProcessBehind(t *testing.T) {
	// The process the worker started has its connection to the gateway
	// open. The gateway is told that the worker is gone all the same: the
	// call is answered, and the next one finds a new worker.
	config := `
version: 1
workload: {kind: python, handler: "e2e_preload:handler", preload: true}
interfaces:
  - {kind: http, port: HTTP_PORT}
health: {address: "127.0.0.1:HEALTH_PORT"}
`
	g := start(t, config, "E2E_PRELOAD_MARKER="+filepath.Join(t.TempDir(), "loaded"))
	g.waitReady()
	_, _, body := g.get("/")
	var before map[string]any
	if err := json.Unmarshal([]byte(body), &before); err != nil {
		t.Fatalf("A worker says: %q", body)
	}
	began := time.Now()
	status, headers, _ := g.get("/leave-child")
	if status != 502 || headers.Get("X-DH-Gateway-Error") != "upstream" || time.Since(began) > 5*time.Second {
		t.Fatalf("A call to a worker that ended: %d %q after %s", status, headers.Get("X-DH-Gateway-Error"), time.Since(began))
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		status, _, body := g.get("/")
		var after map[string]any
		if status == 200 && json.Unmarshal([]byte(body), &after) == nil && after["pid"] != before["pid"] {
			if after["loaded_in"] != before["loaded_in"] {
				t.Errorf("The function was loaded again: %v, then %v", before, after)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("No new worker: %d %s", status, body)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// how it ended is known, though the gateway is not its parent
	if log := g.log.String(); !strings.Contains(log, `"exit_code":3`) {
		t.Errorf("The log does not say how the worker ended:\n%s", log)
	}
}

func TestAJobSaysThatPreloadDoesNotApplyToIt(t *testing.T) {
	config := `
version: 1
workload: {kind: python, handler: "e2e:job_env", preload: true}
interfaces:
  - {kind: job}
health: {address: "127.0.0.1:HEALTH_PORT"}
`
	g := start(t, config, "E2E_MARKER="+filepath.Join(t.TempDir(), "ran"))
	if code := g.exit(30 * time.Second); code != 0 {
		t.Errorf("The job ended with %d", code)
	}
	if log := g.log.String(); !strings.Contains(log, "preload has no effect on a job") {
		t.Errorf("Nothing is said of a setting that does nothing:\n%s", log)
	}
}
