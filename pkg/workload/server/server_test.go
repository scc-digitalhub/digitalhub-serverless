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
			if !healthy.Load() {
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
			HTTPGet: "/health", Models: []string{"my-model", "adapter"},
			Warmup: &Warmup{Path: "/v1/chat/completions?warm=1", Body: []byte(`{"model":"my-model"}`)},
		},
	})
	started := startInBackground(server)
	eventually(t, "the health route is asked", func() bool {
		state, detail := recorded.get(GateInitialized)
		return state == Pending && detail == "GET /health: answered 503"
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
	if state, _ := recorded.get(GateWarm); state != Pending {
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
