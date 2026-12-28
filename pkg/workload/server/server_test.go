// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	pb "github.com/scc-digitalhub/digitalhub-serverless/pkg/proto/inference/v2"
)

// The test executable is also the managed server of the tests: started with
// DH_TEST_SERVER set, it serves HTTP as that variable says and never runs a
// test.
func TestMain(m *testing.M) {
	if address := os.Getenv("DH_TEST_SERVER"); address != "" {
		childServer(address)
		return
	}
	os.Exit(m.Run())
}

// childServer serves at address. DH_TEST_SERVER_EXIT is the status it exits
// with at once, in place of serving; DH_TEST_SERVER_LIVES names a file in
// which it counts its starts, and it exits with status 3 after its first
// request when DH_TEST_SERVER_DIES is set and this is its first start.
func childServer(address string) {
	if code := os.Getenv("DH_TEST_SERVER_EXIT"); code != "" {
		status, _ := strconv.Atoi(code)
		os.Exit(status)
	}
	lives := 1
	if file := os.Getenv("DH_TEST_SERVER_LIVES"); file != "" {
		data, _ := os.ReadFile(file)
		previous, _ := strconv.Atoi(strings.TrimSpace(string(data)))
		lives = previous + 1
		os.WriteFile(file, []byte(strconv.Itoa(lives)), 0o644) // nolint: errcheck
	}
	terminated := make(chan os.Signal, 1)
	signal.Notify(terminated, syscall.SIGTERM)
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") })
	// DH_TEST_SERVER_GRPC serves the inference service there, ready, once
	// DH_TEST_SERVER_GRPC_AFTER has passed: a server that loads before it listens
	if grpcAddress := os.Getenv("DH_TEST_SERVER_GRPC"); grpcAddress != "" {
		go func() {
			delay, _ := time.ParseDuration(os.Getenv("DH_TEST_SERVER_GRPC_AFTER"))
			time.Sleep(delay)
			listener, err := net.Listen("tcp", grpcAddress)
			if err != nil {
				os.Exit(9)
			}
			service := &inference{}
			service.ready.Store(true)
			backend := grpc.NewServer()
			pb.RegisterGRPCInferenceServiceServer(backend, service)
			os.WriteFile(os.Getenv("DH_TEST_SERVER_GRPC_LISTENING"), []byte(time.Now().Format(time.RFC3339Nano)), 0o644) // nolint: errcheck
			backend.Serve(listener)                                                                                      // nolint: errcheck
		}()
	}
	mux.HandleFunc("/life", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, lives) })
	mux.HandleFunc("/die", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "dying")
		go func() {
			time.Sleep(50 * time.Millisecond)
			os.Exit(3)
		}()
	})
	listener, err := net.Listen("tcp", address)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(9)
	}
	go http.Serve(listener, mux) // nolint: errcheck
	<-terminated
	os.Exit(0)
}

// gates records the changes of the gates.
type gates struct {
	mu      sync.Mutex
	changes []string
	state   map[Gate]State
	detail  map[Gate]string
}

func newGates() *gates {
	return &gates{state: map[Gate]State{}, detail: map[Gate]string{}}
}

func (g *gates) set(gate Gate, state State, detail string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.state[gate] != state {
		g.changes = append(g.changes, fmt.Sprintf("%s=%s", gate, state))
	}
	g.state[gate], g.detail[gate] = state, detail
}

func (g *gates) get(gate Gate) (State, string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.state[gate], g.detail[gate]
}

func (g *gates) history() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return strings.Join(g.changes, " ")
}

func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("Still not true after 5 s: %s", what)
}

func freeAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().String()
}

// quick makes the checks of a test fast.
func quick(readiness Readiness) Readiness {
	readiness.Period, readiness.Timeout = 10*time.Millisecond, 500*time.Millisecond
	return readiness
}

func newServer(t *testing.T, opts Options) (*Server, *gates) {
	t.Helper()
	recorded := newGates()
	opts.OnGate = recorded.set
	opts.Readiness = quick(opts.Readiness)
	server, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		server.Close(ctx) // nolint: errcheck
	})
	return server, recorded
}

// startInBackground starts the workload and returns what Start returns.
func startInBackground(server *Server) <-chan error {
	started := make(chan error, 1)
	go func() { started <- server.Start(context.Background()) }()
	return started
}

func serveHTTP(t *testing.T, address string, handler http.Handler) *http.Server {
	t.Helper()
	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	backend := &http.Server{Handler: handler}
	go backend.Serve(listener) // nolint: errcheck
	t.Cleanup(func() { backend.Close() })
	return backend
}

func TestAnExternalServerIsWaitedFor(t *testing.T) {
	address := freeAddress(t)
	server, recorded := newServer(t, Options{HTTP: "http://" + address, Protocol: ProtocolHTTP})
	if server.Managed() {
		t.Fatal("A server without a command is not managed")
	}
	started := startInBackground(server)
	eventually(t, "the gate says what is waited for", func() bool {
		state, detail := recorded.get(GateStarted)
		return state == Pending && strings.Contains(detail, "connection refused") && strings.Contains(detail, address)
	})
	if err := server.Ready(context.Background()); !errors.Is(err, core.ErrUpstream) {
		t.Errorf("Ready before the server is there: %v", err)
	}
	select {
	case err := <-started:
		t.Fatalf("Start returned before the server was there: %v", err)
	default:
	}

	serveHTTP(t, address, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "hello ", r.URL.Path) }))
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	if err := server.Ready(context.Background()); err != nil {
		t.Errorf("Ready: %v", err)
	}
	if got := recorded.history(); got != "started=pending started=passed initialized=passed" {
		t.Errorf("Gates: %s", got)
	}
	if _, err := server.Invoke(context.Background(), &core.Event{}); !errors.Is(err, core.ErrUnsupported) {
		t.Errorf("Invoke: %v", err)
	}

	// what the interfaces relay with
	request, _ := http.NewRequest(http.MethodGet, server.BaseURL().JoinPath("/x").String(), nil)
	response, err := server.Transport().RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if string(body) != "hello /x" {
		t.Errorf("Got %q", body)
	}
}

func TestReadinessIsWhatTheConfigurationAsks(t *testing.T) {
	var healthy, listed atomic.Bool
	var warmups atomic.Int32
	var warmupSeen atomic.Value
	address := freeAddress(t)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			// the path of the check is asked as it is written, query and all
			if !healthy.Load() || r.URL.RawQuery != "verbose=1&x=a%2Fb" {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		case "/v1/models":
			if listed.Load() {
				fmt.Fprint(w, `{"object":"list","data":[{"id":"base"},{"id":"my-model"},{"id":"adapter"}]}`)
			} else {
				fmt.Fprint(w, `{"object":"list","data":[{"id":"base"}]}`)
			}
		case "/v1/chat/completions":
			body, _ := io.ReadAll(r.Body)
			warmupSeen.Store(r.Method + " " + r.URL.RawQuery + " " + r.Header.Get("Content-Type") + " " + r.Header.Get(WarmupHeader) + " " + string(body))
			if warmups.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable) // still loading
			}
		}
	})
	serveHTTP(t, address, handler)
	server, recorded := newServer(t, Options{
		HTTP: "http://" + address, Protocol: ProtocolOpenAI,
		Readiness: Readiness{
			HTTPGet: "/health?verbose=1&x=a%2Fb", Models: []string{"my-model", "adapter"},
			Warmup: &Warmup{Path: "/v1/chat/completions?warm=1", Body: []byte(`{"model":"my-model"}`)},
		},
	})
	started := startInBackground(server)
	eventually(t, "the health route is asked", func() bool {
		state, detail := recorded.get(GateInitialized)
		return state == Pending && detail == "GET /health?verbose=1&x=a%2Fb: answered 503"
	})
	healthy.Store(true)
	eventually(t, "the models are asked", func() bool {
		_, detail := recorded.get(GateInitialized)
		return detail == "GET /v1/models: not listed: my-model, adapter (listed: base)"
	})
	if warmups.Load() != 0 {
		t.Error("The warm-up request was sent before the models were listed")
	}
	listed.Store(true)
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	// refused once, sent again, and then never again
	time.Sleep(60 * time.Millisecond)
	if warmups.Load() != 2 {
		t.Errorf("The warm-up request was sent %d times", warmups.Load())
	}
	if got := warmupSeen.Load(); got != `POST warm=1 application/json 1 {"model":"my-model"}` {
		t.Errorf("The warm-up request: %v", got)
	}
	if got := recorded.history(); got != "started=pending warm=pending started=passed initialized=pending initialized=passed warm=passed" {
		t.Errorf("Gates: %s", got)
	}
}

func TestAServerThatStopsAnsweringIsNotReady(t *testing.T) {
	var healthy atomic.Bool
	healthy.Store(true)
	var warmups atomic.Int32
	address := freeAddress(t)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/warm":
			warmups.Add(1)
		case !healthy.Load():
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	backend := serveHTTP(t, address, handler)
	server, recorded := newServer(t, Options{
		HTTP: "http://" + address, Protocol: ProtocolHTTP,
		Readiness: Readiness{HTTPGet: "/health", FailureThreshold: 5, Warmup: &Warmup{Path: "/warm"}},
	})
	if err := server.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	// failures in a row, up to the threshold, before the gate fails
	healthy.Store(false)
	time.Sleep(25 * time.Millisecond)
	if err := server.Ready(context.Background()); err != nil {
		t.Errorf("Not ready after fewer failures than the threshold: %v", err)
	}
	eventually(t, "the gate fails", func() bool {
		state, detail := recorded.get(GateInitialized)
		return state == Failed && detail == "GET /health: answered 500"
	})
	if err := server.Ready(context.Background()); err == nil || !strings.Contains(err.Error(), "answered 500") {
		t.Errorf("Ready: %v", err)
	}
	healthy.Store(true)
	eventually(t, "the gate passes again", func() bool { return server.Ready(context.Background()) == nil })
	if warmups.Load() != 1 {
		t.Errorf("A server that did not restart was warmed up %d times", warmups.Load())
	}

	// the server goes away, as a container that restarts, and comes back
	backend.Close()
	eventually(t, "the loss of the connection is seen", func() bool {
		state, detail := recorded.get(GateStarted)
		return state == Failed && strings.Contains(detail, "was lost")
	})
	// a gate that had passed and does not hold any more has failed
	if state, _ := recorded.get(GateWarm); state != Failed {
		t.Errorf("The warm gate of a server that went away is %s", state)
	}
	serveHTTP(t, address, handler)
	eventually(t, "the server is ready again", func() bool { return server.Ready(context.Background()) == nil })
	if warmups.Load() != 2 {
		t.Errorf("A server that came back was warmed up %d times in all", warmups.Load())
	}
}

// inference is an Open Inference server that is ready when told.
type inference struct {
	pb.UnimplementedGRPCInferenceServiceServer
	ready, modelReady atomic.Bool
}

func (i *inference) ServerReady(context.Context, *pb.ServerReadyRequest) (*pb.ServerReadyResponse, error) {
	return &pb.ServerReadyResponse{Ready: i.ready.Load()}, nil
}

func (i *inference) ModelReady(_ context.Context, request *pb.ModelReadyRequest) (*pb.ModelReadyResponse, error) {
	return &pb.ModelReadyResponse{Ready: i.modelReady.Load() && request.GetName() == "resnet"}, nil
}

func TestAnOpenInferenceServerSaysWhenItIsReady(t *testing.T) {
	// over HTTP
	var ready, modelReady atomic.Bool
	address := freeAddress(t)
	serveHTTP(t, address, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/health/ready" && ready.Load():
		case r.URL.Path == "/v2/models/resnet/ready" && modelReady.Load():
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	server, recorded := newServer(t, Options{HTTP: "http://" + address, Protocol: ProtocolOpenInference, Readiness: Readiness{Models: []string{"resnet"}}})
	started := startInBackground(server)
	eventually(t, "the server is asked", func() bool {
		_, detail := recorded.get(GateInitialized)
		return detail == "GET /v2/health/ready: answered 503"
	})
	ready.Store(true)
	eventually(t, "the model is asked", func() bool {
		_, detail := recorded.get(GateInitialized)
		return detail == "GET /v2/models/resnet/ready: answered 503"
	})
	modelReady.Store(true)
	if err := <-started; err != nil {
		t.Fatal(err)
	}

	// over gRPC, for a server that has nothing else
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	backend := grpc.NewServer()
	service := &inference{}
	pb.RegisterGRPCInferenceServiceServer(backend, service)
	go backend.Serve(listener) // nolint: errcheck
	t.Cleanup(backend.Stop)
	server, recorded = newServer(t, Options{GRPC: listener.Addr().String(), Protocol: ProtocolOpenInference, Readiness: Readiness{Models: []string{"resnet"}}})
	if server.Transport() != nil || server.BaseURL() != nil || server.Conn() == nil {
		t.Error("A server with gRPC only has a connection and no HTTP")
	}
	started = startInBackground(server)
	eventually(t, "the server is asked over gRPC", func() bool {
		_, detail := recorded.get(GateInitialized)
		return detail == "ServerReady: the server answers that it is not ready"
	})
	service.ready.Store(true)
	eventually(t, "the model is asked over gRPC", func() bool {
		_, detail := recorded.get(GateInitialized)
		return detail == "ModelReady resnet: the server answers that the model is not ready"
	})
	service.modelReady.Store(true)
	if err := <-started; err != nil {
		t.Fatal(err)
	}
}

func managed(t *testing.T, address string, env ...string) Options {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Options{
		HTTP: "http://" + address, Protocol: ProtocolHTTP,
		Command:   []string{executable},
		Env:       append(append(os.Environ(), "DH_TEST_SERVER="+address), env...),
		Readiness: Readiness{HTTPGet: "/health"},
	}
}

func get(t *testing.T, server *Server, path string) string {
	t.Helper()
	request, _ := http.NewRequest(http.MethodGet, server.BaseURL().JoinPath(path).String(), nil)
	response, err := server.Transport().RoundTrip(request)
	if err != nil {
		return "error: " + err.Error()
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return string(body)
}

func TestAManagedServerIsStartedAndStopped(t *testing.T) {
	server, recorded := newServer(t, managed(t, freeAddress(t)))
	if !server.Managed() {
		t.Fatal("A server with a command is managed")
	}
	if err := server.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := get(t, server, "/life"); got != "1" {
		t.Errorf("The server answers %q", got)
	}
	if state, detail := recorded.get(GateStarted); state != Passed || !strings.HasPrefix(detail, "pid ") {
		t.Errorf("Started gate: %s %q", state, detail)
	}
	pid, _ := strconv.Atoi(strings.TrimPrefix(recorded.detail[GateStarted], "pid "))

	began := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(began); elapsed > 2*time.Second {
		t.Errorf("Stopping took %s", elapsed)
	}
	if err := syscall.Kill(pid, 0); err == nil {
		t.Errorf("Process %d is still there after Close", pid)
	}
}

func TestAManagedServerThatExitsEndsTheGateway(t *testing.T) {
	// before it was ever ready: Start says so, with its status
	options := managed(t, freeAddress(t), "DH_TEST_SERVER_EXIT=7")
	server, _ := newServer(t, options)
	err := server.Start(context.Background())
	var exit *ExitError
	if !errors.As(err, &exit) || exit.Code != 7 {
		t.Fatalf("Start returned %v", err)
	}

	// once it had been ready: the exit is reported, for the gateway to follow
	exited := make(chan int, 1)
	options = managed(t, freeAddress(t))
	options.OnExit = func(code int) { exited <- code }
	server, _ = newServer(t, options)
	if err := server.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	get(t, server, "/die")
	select {
	case code := <-exited:
		if code != 3 {
			t.Errorf("Exit status %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("The exit of the server was not reported")
	}
	if err := server.Ready(context.Background()); err == nil || !strings.Contains(err.Error(), "exited with status 3") {
		t.Errorf("Ready after the exit: %v", err)
	}

	// a command that does not exist is not tried again
	options = managed(t, freeAddress(t))
	options.Command = []string{filepath.Join(t.TempDir(), "no-such-server")}
	options.Restart = true
	server, _ = newServer(t, options)
	if err := server.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "starting the server") {
		t.Errorf("Start returned %v", err)
	}
}

func TestAManagedServerIsRestartedInPlace(t *testing.T) {
	lives := filepath.Join(t.TempDir(), "lives")
	options := managed(t, freeAddress(t), "DH_TEST_SERVER_LIVES="+lives)
	options.Restart = true
	exhausted := make(chan struct{}, 1)
	options.OnExit = func(int) { t.Error("A server that is restarted does not end the gateway") }
	var restarts atomic.Int32
	options.OnRestart = func() { restarts.Add(1) }
	options.OnRestartsExhausted = func() { exhausted <- struct{}{} }
	server, recorded := newServer(t, options)
	if err := server.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	get(t, server, "/die")
	eventually(t, "the gates fail", func() bool {
		state, detail := recorded.get(GateInitialized)
		return state == Failed && strings.Contains(detail, "exited with status 3 and is started again")
	})
	deadline := time.Now().Add(10 * time.Second)
	for server.Ready(context.Background()) != nil && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := get(t, server, "/life"); got != "2" {
		t.Errorf("After the restart the server answers %q", got)
	}
	if restarts.Load() != 1 {
		t.Errorf("%d restarts were reported", restarts.Load())
	}
	if got := recorded.history(); got != "started=passed initialized=pending initialized=passed started=failed initialized=failed started=passed initialized=passed" &&
		got != "started=passed initialized=passed started=failed initialized=failed started=passed initialized=passed" {
		t.Errorf("Gates: %s", got)
	}
	select {
	case <-exhausted:
		t.Error("One restart is not too many")
	default:
	}
}

func TestAServerHasATimeToBecomeReady(t *testing.T) {
	address := freeAddress(t)
	serveHTTP(t, address, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	server, _ := newServer(t, Options{
		HTTP: "http://" + address, Protocol: ProtocolHTTP, InitTimeout: 150 * time.Millisecond,
		Readiness: Readiness{HTTPGet: "/health"},
	})
	err := server.Start(context.Background())
	var notReady *NotReadyError
	if !errors.As(err, &notReady) || notReady.Detail != "GET /health: answered 503" || notReady.After < 150*time.Millisecond {
		t.Fatalf("Start returned %v", err)
	}
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func TestCloseDuringTheStartLeavesNoServerBehind(t *testing.T) {
	for round := range 15 {
		address := freeAddress(t)
		server, recorded := newServer(t, managed(t, address))
		go server.Start(context.Background()) // nolint: errcheck
		// as soon as the start has begun, or a moment into it
		for {
			server.mu.Lock()
			began := server.started
			server.mu.Unlock()
			if began {
				break
			}
			time.Sleep(50 * time.Microsecond)
		}
		time.Sleep(time.Duration(round%5) * 300 * time.Microsecond)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		server.Close(ctx) // nolint: errcheck
		cancel()
		if _, detail := recorded.get(GateStarted); strings.HasPrefix(detail, "pid ") {
			pid, _ := strconv.Atoi(strings.TrimPrefix(detail, "pid "))
			if alive(pid) {
				t.Fatalf("Round %d: process %d was started and is still there after Close", round, pid)
			}
		}
		if conn, err := net.DialTimeout("tcp", address, 100*time.Millisecond); err == nil {
			conn.Close()
			t.Fatalf("Round %d: a server listens after Close", round)
		}
	}
}

// leavesAChild is a server that starts a process of its own and exits: its
// leader is gone, and what it started is still there.
func leavesAChild(t *testing.T) (command []string, children func() []int) {
	t.Helper()
	pids := filepath.Join(t.TempDir(), "pids")
	command = []string{"/bin/sh", "-c", "sleep 30 & echo $! >> " + pids + "; exit 3"}
	return command, func() []int {
		data, _ := os.ReadFile(pids)
		var found []int
		for _, line := range strings.Fields(string(data)) {
			pid, _ := strconv.Atoi(line)
			found = append(found, pid)
		}
		return found
	}
}

func TestWhatAServerLeavesBehindGoesWithIt(t *testing.T) {
	// a server that is not restarted
	command, children := leavesAChild(t)
	options := Options{HTTP: "http://" + freeAddress(t), Protocol: ProtocolHTTP, Command: command, Env: os.Environ()}
	server, _ := newServer(t, options)
	var exit *ExitError
	if err := server.Start(context.Background()); !errors.As(err, &exit) || exit.Code != 3 {
		t.Fatalf("Start returned %v", err)
	}
	// killed, and then collected by whoever adopts it: that is not instant
	if left := children(); len(left) != 1 {
		t.Fatalf("The server started %v", left)
	}
	eventually(t, "the process the server started is gone", func() bool { return !alive(children()[0]) })

	// one that is restarted: each life is cleared before the next starts,
	// which would otherwise find its port or its memory taken
	command, children = leavesAChild(t)
	options.Command, options.Restart = command, true
	options.Readiness.Warmup = &Warmup{Path: "/warm"}
	server, recorded := newServer(t, options)
	go server.Start(context.Background()) // nolint: errcheck
	eventually(t, "the server was started twice", func() bool { return len(children()) >= 2 })
	eventually(t, "the process of the first life is gone", func() bool { return !alive(children()[0]) })
	// a server that was never ready has gates that wait: they did not fail
	if history := recorded.history(); strings.Contains(history, "failed") || !strings.Contains(history, "warm=pending") {
		t.Errorf("Gates: %s", history)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	server.Close(ctx) // nolint: errcheck
	started := children()
	eventually(t, "every process is gone after Close", func() bool {
		for _, pid := range started {
			if alive(pid) {
				return false
			}
		}
		return true
	})
	// and nothing more is started
	time.Sleep(100 * time.Millisecond)
	if after := children(); len(after) != len(started) {
		t.Errorf("A server was started after Close: %v, then %v", started, after)
	}
}

func TestTheTimeToBecomeReadyBoundsEverything(t *testing.T) {
	// a warm-up request that is never answered
	address := freeAddress(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	serveHTTP(t, address, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/warm" {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
	}))
	server, _ := newServer(t, Options{
		HTTP: "http://" + address, Protocol: ProtocolHTTP, InitTimeout: 200 * time.Millisecond,
		Readiness: Readiness{Warmup: &Warmup{Path: "/warm", Timeout: 10 * time.Second}},
	})
	began := time.Now()
	err := server.Start(context.Background())
	var notReady *NotReadyError
	if !errors.As(err, &notReady) || !strings.Contains(notReady.Detail, "warm-up") {
		t.Fatalf("Start returned %v", err)
	}
	if elapsed := time.Since(began); elapsed > time.Second {
		t.Errorf("A server with 200 ms to become ready was waited for %s", elapsed)
	}

	// a server that exits at once and is started again: the wait between
	// two starts is part of the time it has
	options := Options{
		HTTP: "http://" + freeAddress(t), Protocol: ProtocolHTTP, InitTimeout: 300 * time.Millisecond,
		Command: []string{"/bin/sh", "-c", "exit 1"}, Env: os.Environ(), Restart: true,
	}
	server, _ = newServer(t, options)
	began = time.Now()
	if err := server.Start(context.Background()); !errors.As(err, &notReady) {
		t.Fatalf("Start returned %v", err)
	}
	if elapsed := time.Since(began); elapsed > 800*time.Millisecond {
		t.Errorf("A server with 300 ms to become ready was waited for %s", elapsed)
	}
}

func TestAServerThatDiesAfterItsTimeToBecomeReadyIsStartedAgain(t *testing.T) {
	lives := filepath.Join(t.TempDir(), "lives")
	options := managed(t, freeAddress(t), "DH_TEST_SERVER_LIVES="+lives)
	options.Restart, options.InitTimeout = true, 2*time.Second
	options.Readiness.Warmup = &Warmup{Path: "/health"}
	server, recorded := newServer(t, options)
	began := time.Now()
	if err := server.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	// the time to become ready passes while the server is ready: it bounds
	// the first wait, and nothing after it
	time.Sleep(time.Until(began.Add(options.InitTimeout + 100*time.Millisecond)))
	get(t, server, "/die")
	eventually(t, "the gates fail", func() bool {
		initialized, _ := recorded.get(GateInitialized)
		warm, _ := recorded.get(GateWarm)
		return initialized == Failed && warm == Failed
	})
	eventually(t, "the server is ready again", func() bool { return server.Ready(context.Background()) == nil })
	if got := get(t, server, "/life"); got != "2" {
		t.Errorf("After the restart the server answers %q", got)
	}
	if state, _ := recorded.get(GateWarm); state != Passed {
		t.Errorf("The warm gate of a server that came back is %s", state)
	}

	// and once more, to stop while the gateway waits to start it again
	get(t, server, "/die")
	eventually(t, "the exit is seen", func() bool { return server.Ready(context.Background()) != nil })
	stopped := make(chan struct{})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		server.Close(ctx) // nolint: errcheck
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return while the server was waited to be started again")
	}
}

func TestAServerThatListensLateOverGRPCIsSeenSoon(t *testing.T) {
	if testing.Short() {
		t.Skip("waits six seconds for a server to listen")
	}
	// gRPC only, and the port opens after six seconds of "loading": by then
	// the default of gRPC would wait several seconds more between attempts
	grpcAddress := freeAddress(t)
	listening := filepath.Join(t.TempDir(), "listening")
	options := managed(t, freeAddress(t), "DH_TEST_SERVER_GRPC="+grpcAddress, "DH_TEST_SERVER_GRPC_AFTER=6s", "DH_TEST_SERVER_GRPC_LISTENING="+listening)
	options.HTTP, options.GRPC, options.Protocol = "", grpcAddress, ProtocolOpenInference
	options.Readiness = Readiness{}
	recorded := newGates()
	options.OnGate = recorded.set
	options.Readiness.Period, options.Readiness.Timeout = 100*time.Millisecond, 500*time.Millisecond
	server, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		server.Close(ctx) // nolint: errcheck
	})
	if err := server.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	ready := time.Now()
	data, _ := os.ReadFile(listening)
	since, err := time.Parse(time.RFC3339Nano, string(data))
	if err != nil {
		t.Fatalf("When the server began to listen: %q", data)
	}
	if late := ready.Sub(since); late > 1500*time.Millisecond {
		t.Errorf("The server was seen ready %s after it began to listen", late.Round(time.Millisecond))
	}
}

// failure is an error that a test sets and a server reads.
type failure struct {
	mu  sync.Mutex
	err error
}

func (f *failure) Store(err error) {
	f.mu.Lock()
	f.err = err
	f.mu.Unlock()
}

func (f *failure) Load() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

func TestOneConnectionThatFailsIsNotARestart(t *testing.T) {
	var warmups atomic.Int32
	address := freeAddress(t)
	serveHTTP(t, address, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/warm" {
			warmups.Add(1)
		}
	}))
	server, recorded := newServer(t, Options{
		HTTP: "http://" + address, Protocol: ProtocolHTTP,
		Readiness: Readiness{FailureThreshold: 4, Warmup: &Warmup{Path: "/warm"}},
	})
	// what the next connections give, in place of real ones
	var failing failure
	var attempts atomic.Int32
	connect := server.dial
	server.dial = func(ctx context.Context) error {
		attempts.Add(1)
		if err := failing.Load(); err != nil {
			return err
		}
		return connect(ctx)
	}
	if err := server.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	// a connection that takes too long, as with a server under load: a few
	// of them change nothing, and the server is not warmed up again
	failing.Store(context.DeadlineExceeded)
	seen := attempts.Load()
	eventually(t, "two connections failed", func() bool { return attempts.Load() >= seen+2 })
	if err := server.Ready(context.Background()); err != nil {
		t.Errorf("Not ready after two slow connections: %v", err)
	}
	failing.Store(nil)
	time.Sleep(50 * time.Millisecond)
	if state, _ := recorded.get(GateStarted); state != Passed || warmups.Load() != 1 {
		t.Errorf("Started gate %s, warmed up %d times", state, warmups.Load())
	}
	// as many in a row as the threshold: gone
	failing.Store(context.DeadlineExceeded)
	eventually(t, "the server is taken for gone", func() bool { state, _ := recorded.get(GateStarted); return state == Failed })
	failing.Store(nil)
	eventually(t, "the server is ready again", func() bool { return server.Ready(context.Background()) == nil })
	if warmups.Load() != 2 {
		t.Errorf("Warmed up %d times in all", warmups.Load())
	}
	// a connection that is refused says so at once
	failing.Store(syscall.ECONNREFUSED)
	seen = attempts.Load()
	eventually(t, "the server is taken for gone at once", func() bool { state, _ := recorded.get(GateStarted); return state == Failed })
	if after := attempts.Load() - seen; after > 2 {
		t.Errorf("A refused connection was tried %d times before the server was taken for gone", after)
	}
}

func TestAServerOnAUnixSocket(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "dh-server-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "server.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	backend := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s over a socket, host %s", r.URL.Path, r.Host)
	})}
	go backend.Serve(listener) // nolint: errcheck
	t.Cleanup(func() { backend.Close() })

	server, _ := newServer(t, Options{HTTP: "unix://" + socket, Protocol: ProtocolHTTP, Readiness: Readiness{HTTPGet: "/health"}})
	if err := server.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := get(t, server, "/v1/models"); got != "/v1/models over a socket, host localhost" {
		t.Errorf("Got %q", got)
	}
}

func TestTheChecksMustFitTheServer(t *testing.T) {
	cases := []struct {
		options Options
		want    string
	}{
		{Options{}, "needs workload.http, workload.grpc or both"},
		{Options{HTTP: "https://127.0.0.1:1"}, "must be http://host:port or unix:///path"},
		{Options{HTTP: "unix://relative.sock"}, "must be absolute"},
		{Options{GRPC: "http://127.0.0.1:1"}, "must be host:port or unix:///path"},
		{Options{GRPC: "127.0.0.1:1", Readiness: Readiness{HTTPGet: "/health"}}, "needs workload.http"},
		{Options{HTTP: "http://127.0.0.1:1", Readiness: Readiness{GRPC: true}}, "needs workload.grpc"},
		{Options{HTTP: "http://127.0.0.1:1", Protocol: ProtocolHTTP, Readiness: Readiness{Models: []string{"m"}}}, "needs an openai or an openinference interface"},
		{Options{GRPC: "127.0.0.1:1", Protocol: ProtocolOpenAI, Readiness: Readiness{Models: []string{"m"}}}, "needs workload.http"},
		{Options{GRPC: "127.0.0.1:1", Readiness: Readiness{Warmup: &Warmup{Path: "/"}}}, "needs workload.http"},
		{Options{HTTP: "http://127.0.0.1:1", GRPC: "127.0.0.1:2", Protocol: ProtocolOpenAI, Readiness: Readiness{GRPC: true}}, "no meaning with an openai interface"},
	}
	for _, c := range cases {
		server, err := New(c.options)
		if err == nil {
			server.Close(context.Background()) // nolint: errcheck
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: got %v, want %q", c.options, err, c.want)
		}
	}
}

func TestAnAddressOutsideThePodMustBeAllowed(t *testing.T) {
	for _, address := range []string{"http://127.0.0.1:8000", "http://localhost:8000/prefix", "http://[::1]:8000", "unix:///run/server.sock"} {
		if err := CheckAddresses(address, "", false); err != nil {
			t.Errorf("%s: %v", address, err)
		}
	}
	for _, address := range []string{"127.0.0.1:9000", "localhost:9000", "unix:///run/grpc.sock"} {
		if err := CheckAddresses("", address, false); err != nil {
			t.Errorf("%s: %v", address, err)
		}
	}
	for _, address := range []string{"http://10.0.0.5:8000", "http://model-server:8000", "http://0.0.0.0:8000"} {
		err := CheckAddresses(address, "", false)
		if err == nil || !strings.Contains(err.Error(), "workload.allowRemote") {
			t.Errorf("%s: %v", address, err)
		}
		if err := CheckAddresses(address, "", true); err != nil {
			t.Errorf("%s, allowed: %v", address, err)
		}
	}
	if err := CheckAddresses("", "model-server:9000", false); err == nil {
		t.Error("A remote gRPC address was accepted")
	}
	if err := CheckAddresses("", "", false); err == nil {
		t.Error("A server without an address was accepted")
	}
	if err := CheckAddresses("ftp://x", "", true); err == nil {
		t.Error("An address that is not HTTP was accepted")
	}
}

// The check of a server follows from its interface when the configuration
// names none.
func TestTheDefaultCheckIsThatOfTheInterface(t *testing.T) {
	names := func(opts Options) string {
		server, err := New(opts)
		if err != nil {
			t.Fatal(err)
		}
		defer server.Close(context.Background()) // nolint: errcheck
		var checks []string
		for _, current := range server.checks {
			checks = append(checks, current.name)
		}
		return strings.Join(checks, ", ")
	}
	const overHTTP, overGRPC = "http://127.0.0.1:9000", "127.0.0.1:9001"
	for name, c := range map[string]struct {
		opts Options
		want string
	}{
		"http":             {Options{HTTP: overHTTP, Protocol: ProtocolHTTP}, "connection"},
		"openai":           {Options{HTTP: overHTTP, Protocol: ProtocolOpenAI}, "GET /v1/models"},
		"openai, a path":   {Options{HTTP: overHTTP, Protocol: ProtocolOpenAI, Readiness: Readiness{HTTPGet: "/health"}}, "GET /health"},
		"openai, tcp":      {Options{HTTP: overHTTP, Protocol: ProtocolOpenAI, Readiness: Readiness{TCP: true}}, "connection"},
		"openai, both":     {Options{HTTP: overHTTP, Protocol: ProtocolOpenAI, Readiness: Readiness{HTTPGet: "/health", Models: []string{"m"}}}, "GET /health, GET /v1/models"},
		"extproc":          {Options{GRPC: overGRPC, Protocol: ProtocolExtProc}, "gRPC connection"},
		"extproc and HTTP": {Options{HTTP: overHTTP, GRPC: overGRPC, Protocol: ProtocolExtProc}, "gRPC connection"},
		"extproc, a path":  {Options{HTTP: overHTTP, GRPC: overGRPC, Protocol: ProtocolExtProc, Readiness: Readiness{HTTPGet: "/health"}}, "GET /health"},
		"extproc, tcp":     {Options{GRPC: overGRPC, Protocol: ProtocolExtProc, Readiness: Readiness{TCP: true}}, "connection"},
	} {
		if got := names(c.opts); got != c.want {
			t.Errorf("%s: held to %q, expected %q", name, got, c.want)
		}
	}
}

func TestAnOpenAIServerIsAskedForItsModels(t *testing.T) {
	var ready atomic.Bool
	address := freeAddress(t)
	serveHTTP(t, address, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || !ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	server, recorded := newServer(t, Options{HTTP: "http://" + address, Protocol: ProtocolOpenAI})
	started := startInBackground(server)
	eventually(t, "the models are asked for", func() bool {
		_, detail := recorded.get(GateInitialized)
		return detail == "GET /v1/models: answered 503"
	})
	ready.Store(true)
	if err := <-started; err != nil {
		t.Fatal(err)
	}
}

func TestAnOpenPortIsNotAProcessor(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// open, and nothing serves on it yet
	server, recorded := newServer(t, Options{GRPC: listener.Addr().String(), Protocol: ProtocolExtProc})
	started := startInBackground(server)
	eventually(t, "the gRPC connection is waited for", func() bool {
		_, detail := recorded.get(GateInitialized)
		return strings.HasPrefix(detail, "gRPC connection: ")
	})
	backend := grpc.NewServer()
	go backend.Serve(listener) // nolint: errcheck
	t.Cleanup(backend.Stop)
	if err := <-started; err != nil {
		t.Fatal(err)
	}
}

func TestAnOpenAIServerThatWantsAKeyIsUp(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		address := freeAddress(t)
		serveHTTP(t, address, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }))
		server, _ := newServer(t, Options{HTTP: "http://" + address, Protocol: ProtocolOpenAI})
		select {
		case err := <-startInBackground(server):
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%d: the server does not become ready", code)
		}
		// models that are named have to be seen in the list
		server, recorded := newServer(t, Options{HTTP: "http://" + address, Protocol: ProtocolOpenAI, Readiness: Readiness{Models: []string{"m"}}})
		startInBackground(server)
		eventually(t, "the list is refused", func() bool {
			_, detail := recorded.get(GateInitialized)
			return strings.HasPrefix(detail, fmt.Sprintf("GET /v1/models: answered %d: the server wants credentials", code))
		})
	}
}
