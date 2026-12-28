// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/obs"
	"github.com/scc-digitalhub/digitalhub-serverless/test/worker/sampleworker"
)

// These tests run the dhgateway executable as a container would: a
// configuration file, a Python function, signals, exit codes.

var gatewayBinary string

func TestMain(m *testing.M) {
	// the test executable is also a worker that is not Python
	if opts, is := sampleworker.FromEnvironment(); is {
		os.Exit(sampleworker.Run(opts))
	}
	// and the server the gateway is put in front of
	if os.Getenv("DH_TEST_UPSTREAM") != "" {
		serveUpstream()
		return
	}
	dir, err := os.MkdirTemp("", "dhgateway-e2e-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	gatewayBinary = filepath.Join(dir, "dhgateway")
	if prebuilt := os.Getenv("DH_TEST_GATEWAY"); prebuilt != "" {
		// a gateway built otherwise, as the one with the TVM binding is
		gatewayBinary = prebuilt
	} else {
		build := exec.Command("go", "build", "-o", gatewayBinary, ".")
		build.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := build.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "building dhgateway: %v\n%s", err, out)
			os.Exit(1)
		}
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

// syncBuffer collects the output of the gateway while the test reads it.
type syncBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

// gateway is a running dhgateway.
type gateway struct {
	t      *testing.T
	cmd    *exec.Cmd
	done   chan struct{}
	log    *syncBuffer
	URL    string // of the http interface
	Health string // of the health endpoint
}

// start writes the configuration, with free ports in place of HTTP_PORT and
// HEALTH_PORT, and runs the gateway on it.
func start(t *testing.T, config string, env ...string) *gateway {
	t.Helper()
	python := os.Getenv("DH_TEST_PYTHON")
	if python == "" {
		var err error
		if python, err = exec.LookPath("python3"); err != nil {
			t.Skip("no python3 on PATH")
		}
	}
	functions, _ := filepath.Abs(filepath.Join("testdata", "functions"))
	packages, _ := filepath.Abs(filepath.Join("..", "..", "py"))
	return launch(t, config, append([]string{"DH_PYTHON=" + python, "PYTHONPATH=" + functions + string(os.PathListSeparator) + packages}, env...)...)
}

// launch is start for a gateway that needs no Python: one in front of a
// server. An empty configuration runs the gateway without a file, on its
// environment.
func launch(t *testing.T, config string, env ...string) *gateway {
	t.Helper()
	httpPort, healthPort := freePort(t), freePort(t)
	config = strings.NewReplacer("HTTP_PORT", fmt.Sprint(httpPort), "HEALTH_PORT", fmt.Sprint(healthPort)).Replace(config)
	path := filepath.Join(t.TempDir(), "dh-gateway.yaml")
	if err := os.WriteFile(path, []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	g := &gateway{
		t: t, done: make(chan struct{}), log: &syncBuffer{},
		URL: fmt.Sprintf("http://127.0.0.1:%d", httpPort), Health: fmt.Sprintf("http://127.0.0.1:%d", healthPort),
	}
	g.cmd = exec.Command(gatewayBinary, "run", "--config", path)
	g.cmd.Env = os.Environ()
	if config == "" {
		g.cmd = exec.Command(gatewayBinary, "run")
		g.cmd.Env = append(g.cmd.Env, fmt.Sprintf("DH_HTTP_PORT=%d", httpPort), fmt.Sprintf("DH_HEALTH_ADDR=127.0.0.1:%d", healthPort))
	}
	g.cmd.Env = append(g.cmd.Env, env...)
	g.cmd.Stdout, g.cmd.Stderr = g.log, g.log
	// a process the gateway left behind may hold its output open: the test
	// does not wait for it
	g.cmd.WaitDelay = 3 * time.Second
	if err := g.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		g.cmd.Wait() // nolint: errcheck
		close(g.done)
	}()
	t.Cleanup(func() {
		select {
		case <-g.done:
		default:
			// asked to stop first, so that it stops what it started: a
			// gateway that is killed leaves its workload behind
			g.cmd.Process.Signal(syscall.SIGTERM) // nolint: errcheck
			select {
			case <-g.done:
			case <-time.After(10 * time.Second):
				g.cmd.Process.Kill() // nolint: errcheck
				<-g.done
			}
		}
		if t.Failed() {
			t.Logf("Gateway output:\n%s", g.log.String())
		}
	})
	return g
}

// exit waits for the gateway to exit and returns its exit code.
func (g *gateway) exit(timeout time.Duration) int {
	g.t.Helper()
	select {
	case <-g.done:
		return g.cmd.ProcessState.ExitCode()
	case <-time.After(timeout):
		g.t.Fatalf("The gateway is still running after %s", timeout)
		return -1
	}
}

// status asks a health endpoint.
func (g *gateway) status(path string) (int, obs.Status) {
	var status obs.Status
	response, err := http.Get(g.Health + path)
	if err != nil {
		return 0, status
	}
	defer response.Body.Close()
	json.NewDecoder(response.Body).Decode(&status) // nolint: errcheck
	return response.StatusCode, status
}

func (g *gateway) waitReady() {
	g.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-g.done:
			g.t.Fatalf("The gateway exited before it was ready")
		default:
		}
		if code, _ := g.status("/ready"); code == http.StatusOK {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	g.t.Fatal("The gateway is not ready")
}

func (g *gateway) get(path string, headers ...string) (int, http.Header, string) {
	g.t.Helper()
	request, _ := http.NewRequest(http.MethodGet, g.URL+path, nil)
	for index := 0; index+1 < len(headers); index += 2 {
		request.Header.Set(headers[index], headers[index+1])
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		g.t.Fatalf("GET %s: %v", path, err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, response.Header, string(body)
}

const serviceConfig = `
version: 1
name: e2e
workload: {kind: python, handler: "e2e:handler", workers: 1}
interfaces:
  - {kind: http, port: HTTP_PORT, maxBodySize: 64Ki}
health: {address: "127.0.0.1:HEALTH_PORT"}
`

func TestServiceLifecycle(t *testing.T) {
	g := start(t, serviceConfig, "E2E_INIT_SECONDS=0.7")

	// while init_context runs: not ready, the gate says why, the port is closed
	deadline := time.Now().Add(10 * time.Second)
	sawInit := false
	for !sawInit && time.Now().Before(deadline) {
		code, status := g.status("/ready")
		if code == http.StatusServiceUnavailable {
			for _, gate := range status.Gates {
				if gate.Name == obs.GateInitialized && strings.Contains(gate.Detail, "init_context") {
					sawInit = true
				}
			}
		}
		if code == http.StatusOK {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !sawInit {
		t.Error("Expected /ready to report init_context as pending")
	}
	if code, _ := g.status("/startup"); code != http.StatusServiceUnavailable && code != http.StatusOK {
		t.Errorf("/startup: unexpected status %d", code)
	}
	if connection, err := net.DialTimeout("tcp", strings.TrimPrefix(g.URL, "http://"), time.Second); err == nil {
		connection.Close()
		if code, _ := g.status("/ready"); code != http.StatusOK {
			t.Error("The interface port is open before the gateway is ready")
		}
	}

	g.waitReady()
	code, status := g.status("/startup")
	if code != http.StatusOK || !status.Ready || status.Phase != "ready" || len(status.Gates) != 5 {
		t.Errorf("Unexpected /startup: %d %+v", code, status)
	}
	if code, _ := g.status("/live"); code != http.StatusOK {
		t.Errorf("/live: %d", code)
	}
	if code, _, body := g.get("/"); code != 200 || body != "ok" {
		t.Errorf("Unexpected answer: %d %q", code, body)
	}

	// a body over the limit of the interface
	response, err := http.Post(g.URL+"/big", "application/octet-stream", bytes.NewReader(make([]byte, 100*1024)))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("Expected 413 for a body over maxBodySize, got %d", response.StatusCode)
	}

	// a streamed answer
	if code, _, body := g.get("/stream"); code != 200 || body != "part 0\npart 1\npart 2\n" {
		t.Errorf("Unexpected stream: %d %q", code, body)
	}

	// the trace of the client reaches the log of the function
	g.get("/log?marker=traced", "traceparent", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
	if log := g.log.String(); !strings.Contains(log, `"trace_id": "0af7651916cd43dd8448eb211c80319c"`) || !strings.Contains(log, `"marker": "traced"`) {
		t.Errorf("Expected the log of the function to carry the trace of the client")
	}

	// SIGTERM lets the request in flight finish, then the gateway exits with 0
	slow := make(chan string, 1)
	go func() {
		_, _, body := g.get("/slow?seconds=1")
		slow <- body
	}()
	time.Sleep(200 * time.Millisecond)
	g.cmd.Process.Signal(syscall.SIGTERM) // nolint: errcheck
	if body := <-slow; body != "slow done" {
		t.Errorf("The request in flight was not answered: %q", body)
	}
	if code := g.exit(15 * time.Second); code != 0 {
		t.Errorf("Expected exit code 0 after SIGTERM, got %d", code)
	}
	for _, expected := range []string{`"gate":"workload.started","state":"passed"`, `"gate":"workload.initialized","state":"passed"`, `"msg":"gateway stopped"`} {
		if !strings.Contains(g.log.String(), expected) {
			t.Errorf("Expected the log to contain %s", expected)
		}
	}
}

func TestBusyAnswerNamesTheGateway(t *testing.T) {
	g := start(t, strings.Replace(serviceConfig, "workers: 1", "workers: 1, queueTimeout: 100ms", 1))
	g.waitReady()
	slow := make(chan int, 1)
	go func() {
		code, _, _ := g.get("/slow?seconds=1")
		slow <- code
	}()
	time.Sleep(300 * time.Millisecond)
	code, header, body := g.get("/")
	if code != http.StatusServiceUnavailable || header.Get("X-DH-Gateway-Error") != "busy" || body != "" {
		t.Errorf("Expected 503 from the gateway, got %d %q %q", code, header.Get("X-DH-Gateway-Error"), body)
	}
	if code := <-slow; code != http.StatusOK {
		t.Errorf("The request that kept the worker busy failed: %d", code)
	}
}

func TestInitFailureExitsWithTwo(t *testing.T) {
	g := start(t, strings.Replace(serviceConfig, "e2e:handler", "e2e_broken:handler", 1))
	if code := g.exit(30 * time.Second); code != 2 {
		t.Errorf("Expected exit code 2, got %d", code)
	}
	if !strings.Contains(g.log.String(), "the model could not be loaded") {
		t.Error("Expected the log to carry the error of init_context")
	}
}

func TestInvalidConfigurationExitsWith125(t *testing.T) {
	g := start(t, "version: 1\nworkload: {kind: python}\ninterfaces: [{kind: http}]\n")
	if code := g.exit(15 * time.Second); code != 125 {
		t.Errorf("Expected exit code 125, got %d", code)
	}
	if !strings.Contains(g.log.String(), "missing property 'handler'") {
		t.Errorf("Expected the problem to be named, got:\n%s", g.log.String())
	}
}

func TestPrepareStep(t *testing.T) {
	config := strings.Replace(serviceConfig, `workers: 1}`,
		`workers: 1, prepare: {command: ["/bin/sh", "-c", "echo E2E_PREPARED=yes >> $DH_PREPARE_ENV"]}}`, 1)
	g := start(t, config)
	g.waitReady()
	if _, _, body := g.get("/env?name=E2E_PREPARED"); body != "yes" {
		t.Errorf("The environment of the prepare step did not reach the function: %q", body)
	}
	_, status := g.status("/ready")
	if status.Gates[0].Name != obs.GatePrepared || status.Gates[0].State != obs.GatePassed {
		t.Errorf("Expected the prepare gate to have passed: %+v", status.Gates[0])
	}

	failing := start(t, strings.Replace(serviceConfig, `workers: 1}`, `workers: 1, prepare: {command: ["/bin/sh", "-c", "exit 9"]}}`, 1))
	if code := failing.exit(15 * time.Second); code != 126 {
		t.Errorf("Expected exit code 126 for a failing prepare step, got %d", code)
	}
}

const jobConfig = `
version: 1
workload: {kind: python, handler: "HANDLER"}
interfaces:
  - {kind: job JOB_ATTRIBUTES}
health: {address: "127.0.0.1:HEALTH_PORT"}
`

func jobWith(handler, attributes string) string {
	return strings.NewReplacer("HANDLER", handler, "JOB_ATTRIBUTES", attributes).Replace(jobConfig)
}

func TestJobInputAndPrepare(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "marker")
	config := strings.Replace(jobWith("e2e:job_env", `, input: {"n": 1}`), `handler: "e2e:job_env"}`,
		`handler: "e2e:job_env", prepare: {command: ["/bin/sh", "-c", "echo E2E_PREPARED=yes >> $DH_PREPARE_ENV"]}}`, 1)
	g := start(t, config, "E2E_MARKER="+marker)
	if code := g.exit(30 * time.Second); code != 0 {
		t.Fatalf("Expected exit code 0, got %d", code)
	}
	content, _ := os.ReadFile(marker)
	if string(content) != `yes|False|{"n":1}` && string(content) != `yes|True|{"n":1}` {
		t.Errorf("Unexpected job environment and input: %q", content)
	}
}

func TestJobTimeoutExitsWith124(t *testing.T) {
	g := start(t, jobWith("e2e:job_sleep", `, timeout: 1s`))
	begin := time.Now()
	if code := g.exit(30 * time.Second); code != 124 {
		t.Errorf("Expected exit code 124, got %d", code)
	}
	if time.Since(begin) > 15*time.Second {
		t.Error("The timeout did not stop the job in time")
	}
}

func TestJobIsStoppedBySigterm(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "marker")
	g := start(t, jobWith("e2e:job_sleep", ""), "E2E_MARKER="+marker)
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	g.cmd.Process.Signal(syscall.SIGTERM) // nolint: errcheck
	if code := g.exit(30 * time.Second); code != 128+15 {
		t.Errorf("Expected exit code 143, got %d", code)
	}
	if content, _ := os.ReadFile(marker); string(content) != "finally ran" {
		t.Errorf("The finally block of the handler did not run: %q", content)
	}
}

func TestCommandJobPropagatesTheExitCode(t *testing.T) {
	g := start(t, `
version: 1
workload: {kind: command, command: ["/bin/sh", "-c", "exit 42"]}
interfaces: [{kind: job}]
health: {address: "127.0.0.1:HEALTH_PORT"}
`)
	if code := g.exit(15 * time.Second); code != 42 {
		t.Errorf("Expected exit code 42, got %d", code)
	}
	missing := start(t, `
version: 1
workload: {kind: command, command: ["no-such-command-anywhere"]}
interfaces: [{kind: job}]
health: {address: "127.0.0.1:HEALTH_PORT"}
`)
	if code := missing.exit(15 * time.Second); code != 126 {
		t.Errorf("Expected exit code 126 for a command that cannot start, got %d", code)
	}
}

func runCommand(t *testing.T, args ...string) (int, string) {
	t.Helper()
	command := exec.Command(gatewayBinary, args...)
	out, _ := command.CombinedOutput()
	return command.ProcessState.ExitCode(), string(out)
}

func TestValidateCommand(t *testing.T) {
	valid, _ := filepath.Abs(filepath.Join("..", "..", "pkg", "config", "testdata", "valid"))
	if code, out := runCommand(t, "validate", "--config", filepath.Join(valid, "python-service.yaml")); code != 0 {
		t.Errorf("Expected a valid configuration, got %d: %s", code, out)
	}
	invalid, _ := filepath.Abs(filepath.Join("..", "..", "pkg", "config", "testdata", "invalid", "python-unknown-key.yaml"))
	if code, out := runCommand(t, "validate", "--config", invalid); code != 125 || !strings.Contains(out, "maxWorkers") {
		t.Errorf("Expected 125 naming the unknown key, got %d: %s", code, out)
	}
	// every key of a Python workload, preload among them
	if code, out := runCommand(t, "validate", "--config", filepath.Join(valid, "python-full.yaml")); code != 0 {
		t.Errorf("Expected a valid configuration, got %d: %s", code, out)
	}
	if code, _ := runCommand(t, "validate", "--config", "/no/such/file.yaml"); code != 125 {
		t.Errorf("Expected 125 for a missing file, got %d", code)
	}
}

func TestHealthcheckAndVersionCommands(t *testing.T) {
	g := start(t, serviceConfig)
	g.waitReady()
	address := strings.TrimPrefix(g.Health, "http://")
	if code, out := runCommand(t, "healthcheck", "--address", address); code != 0 {
		t.Errorf("Expected the health check to pass, got %d: %s", code, out)
	}
	if code, _ := runCommand(t, "healthcheck", "--address", fmt.Sprintf("127.0.0.1:%d", freePort(t))); code != 1 {
		t.Errorf("Expected the health check to fail on a closed port, got %d", code)
	}
	if code, out := runCommand(t, "version"); code != 0 || !strings.HasPrefix(out, "dhgateway ") {
		t.Errorf("Unexpected version output: %d %q", code, out)
	}
	if code, _ := runCommand(t, "frobnicate"); code != 125 {
		t.Errorf("Expected 125 for an unknown command, got %d", code)
	}
}

// TestTelemetryExport runs the gateway with an OTLP endpoint and the
// Prometheus endpoint, and checks that traces and metrics leave it.
func TestTelemetryExport(t *testing.T) {
	type export struct {
		path string
		body []byte
	}
	exports := make(chan export, 64)
	collector := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		exports <- export{r.URL.Path, body}
		w.Header().Set("Content-Type", "application/x-protobuf")
	})}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go collector.Serve(listener) // nolint: errcheck
	defer collector.Close()

	g := start(t, serviceConfig+"metrics: {prometheus: true}\n",
		"OTEL_EXPORTER_OTLP_ENDPOINT=http://"+listener.Addr().String(), "OTEL_METRIC_EXPORT_INTERVAL=500",
		"PROJECT_NAME=demo", "RUN_ID=run-1")
	g.waitReady()
	if code, _, _ := g.get("/"); code != 200 {
		t.Fatalf("Unexpected status %d", code)
	}

	// the scrape endpoint, on the health port
	response, err := http.Get(g.Health + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	scraped, _ := io.ReadAll(response.Body)
	response.Body.Close()
	for _, metric := range []string{"http_server_request_duration_seconds", "dh_gateway_upstream_duration_seconds", "dh_gateway_wait_duration_seconds",
		"dh_workload_ready", "dh_workload_restarts", "dh_workload_abandoned", "dh_workload_startup_duration_seconds"} {
		if !strings.Contains(string(scraped), metric) {
			t.Errorf("Expected %s in the scrape:\n%.600s", metric, scraped)
		}
	}

	// stopping flushes the spans
	g.cmd.Process.Signal(syscall.SIGTERM) // nolint: errcheck
	if code := g.exit(15 * time.Second); code != 0 {
		t.Errorf("Expected exit code 0, got %d", code)
	}
	var traces, metrics []byte
	for len(exports) > 0 {
		received := <-exports
		switch received.path {
		case "/v1/traces":
			traces = append(traces, received.body...)
		case "/v1/metrics":
			metrics = append(metrics, received.body...)
		}
	}
	// the payloads are protobuf: names and attribute values are readable in them
	for _, expected := range []string{"e2e", "digitalhub.serverless.gateway", "dh.project", "demo", "run-1", "http.response.status_code", "GET"} {
		if !bytes.Contains(traces, []byte(expected)) {
			t.Errorf("Expected %q in the exported traces (%d bytes)", expected, len(traces))
		}
	}
	for _, expected := range []string{"http.server.request.duration", "dh.gateway.upstream.duration"} {
		if !bytes.Contains(metrics, []byte(expected)) {
			t.Errorf("Expected %q in the exported metrics (%d bytes)", expected, len(metrics))
		}
	}
}

// TestQueueTimeoutBoundsTheWaitForABusyWorker is the case of a caller that
// gave up on a plain handler: the handler goes on, the worker stays busy, and
// the next call must be rejected when the queue timeout passes, not served
// when the worker is free at last.
func TestQueueTimeoutBoundsTheWaitForABusyWorker(t *testing.T) {
	g := start(t, strings.Replace(serviceConfig, "workers: 1", "workers: 1, queueTimeout: 500ms", 1))
	g.waitReady()

	impatient := &http.Client{Timeout: 200 * time.Millisecond}
	if response, err := impatient.Get(g.URL + "/slow?seconds=4"); err == nil {
		response.Body.Close()
		t.Fatal("Expected the client to give up on the slow call")
	}
	begin := time.Now()
	code, header, _ := g.get("/")
	waited := time.Since(begin)
	if code != http.StatusServiceUnavailable || header.Get("X-DH-Gateway-Error") != "busy" {
		t.Errorf("Expected 503 busy, got %d %q", code, header.Get("X-DH-Gateway-Error"))
	}
	if waited < 400*time.Millisecond || waited > 2*time.Second {
		t.Errorf("Expected the rejection after about 500 ms, got it after %s", waited)
	}
}

func TestLogLevelReachesTheFunction(t *testing.T) {
	quiet := start(t, serviceConfig+"log: {level: warn}\n")
	quiet.waitReady()
	quiet.get("/log?marker=quiet")
	verbose := start(t, serviceConfig+"log: {level: debug}\n")
	verbose.waitReady()
	verbose.get("/debug?marker=verbose")
	// the function writes its line before it answers
	if strings.Contains(quiet.log.String(), `"marker": "quiet"`) {
		t.Error("An info line of the function was logged at level warn")
	}
	if !strings.Contains(verbose.log.String(), `"marker": "verbose"`) {
		t.Error("A debug line of the function was not logged at level debug")
	}
}

func TestPrometheusEndpointFromTheEnvironment(t *testing.T) {
	g := start(t, serviceConfig, "DH_METRICS_PROMETHEUS=true")
	g.waitReady()
	g.get("/")
	response, err := http.Get(g.Health + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	scraped, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK || !strings.Contains(string(scraped), "http_server_request_duration_seconds") {
		t.Errorf("Expected the scrape endpoint, got %d: %.200s", response.StatusCode, scraped)
	}
}

// TestARequestIsNamedByItsRouteInTheMetrics is the route templates of the
// http interface, in front of a function.
func TestARequestIsNamedByItsRouteInTheMetrics(t *testing.T) {
	g := start(t, strings.Replace(serviceConfig, "kind: http,", `kind: http, routes: ["/echo/{id}"],`, 1)+"metrics: {prometheus: true}\n")
	g.waitReady()
	g.get("/echo/7")
	g.get("/other/8")
	response, err := http.Get(g.Health + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	scraped, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if !strings.Contains(string(scraped), `http_route="/echo/{id}"`) || strings.Contains(string(scraped), "/other/8") {
		t.Errorf("Expected the route and no path in the scrape:\n%.1500s", scraped)
	}
}

// TestAWorkerThatKeepsAnAbandonedCallIsReplaced is the caller that gave up
// on a plain handler, with abandonTimeout: the function is served again long
// before the handler returns.
func TestAWorkerThatKeepsAnAbandonedCallIsReplaced(t *testing.T) {
	g := start(t, strings.Replace(serviceConfig, "workers: 1", "workers: 1, queueTimeout: 20s, abandonTimeout: 300ms", 1)+"metrics: {prometheus: true}\n")
	g.waitReady()
	impatient := &http.Client{Timeout: 200 * time.Millisecond}
	if response, err := impatient.Get(g.URL + "/slow?seconds=60"); err == nil {
		response.Body.Close()
		t.Fatal("Expected the client to give up on the slow call")
	}
	if code, _, _ := g.get("/"); code != 200 {
		t.Errorf("The next call is answered %d", code)
	}
	response, err := http.Get(g.Health + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	scraped, _ := io.ReadAll(response.Body)
	response.Body.Close()
	for _, name := range []string{"dh_workload_restarts", "dh_workload_abandoned"} {
		if !regexp.MustCompile(name + `[a-z_]*\{[^}]*dh_workload_kind="python"[^}]*\} 1\n`).Match(scraped) {
			t.Errorf("Expected one of %s in the scrape:\n%s", name, scraped)
		}
	}
	if !strings.Contains(g.log.String(), "a worker is to be replaced: it still handles a call that was given up") {
		t.Error("The log does not say why the worker was replaced")
	}
}
