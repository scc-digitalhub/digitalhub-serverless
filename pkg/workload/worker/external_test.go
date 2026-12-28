// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/test/worker/sampleworker"
)

// The test binary is also a worker that is not Python: started with
// DH_SAMPLE_WORKER set, it runs the sample worker and never a test.
func TestMain(m *testing.M) {
	if opts, is := sampleworker.FromEnvironment(); is {
		os.Exit(sampleworker.Run(opts))
	}
	os.Exit(m.Run())
}

func self(t *testing.T) string {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return executable
}

// socketAddress returns the address of a Unix socket in a directory with a
// short name: the path of a socket has about a hundred bytes.
func socketAddress(t *testing.T) string {
	t.Helper()
	directory, err := os.MkdirTemp("/tmp", "dhw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	return "unix://" + filepath.Join(directory, "worker.sock")
}

func tcpAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return "tcp://" + listener.Addr().String()
}

// listening starts a sample worker that listens at address, as its own
// container would, and returns what stops it.
func listening(t *testing.T, address string, env ...string) *exec.Cmd {
	t.Helper()
	command := exec.Command(self(t))
	command.Env = append(append(os.Environ(), "DH_SAMPLE_WORKER="+address), env...)
	command.Stderr = os.Stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		command.Process.Kill() // nolint: errcheck
		command.Wait()         // nolint: errcheck
	})
	return command
}

func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("Still not true after 10 s: %s", what)
}

// states keeps what the pool said of its readiness.
type states struct {
	mu   sync.Mutex
	seen []State
}

func (s *states) add(state State) {
	s.mu.Lock()
	s.seen = append(s.seen, state)
	s.mu.Unlock()
}

func (s *states) last() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.seen) == 0 {
		return State{}
	}
	return s.seen[len(s.seen)-1]
}

func (s *states) details() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var all []string
	for _, state := range s.seen {
		all = append(all, state.Detail)
	}
	return strings.Join(all, " | ")
}

// connect starts a pool for the worker at address.
func connect(t *testing.T, address string, change func(*Options)) (*Pool, *states, error) {
	t.Helper()
	seen := &states{}
	opts := Options{Address: address, RetryPeriod: 20 * time.Millisecond, InitTimeout: 20 * time.Second, OnState: seen.add}
	if change != nil {
		change(&opts)
	}
	pool := NewPool(opts)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		pool.Close(ctx) // nolint: errcheck
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return pool, seen, pool.Start(ctx)
}

func described(t *testing.T, response *core.Response) map[string]any {
	t.Helper()
	var seen map[string]any
	if err := json.Unmarshal(response.Body, &seen); err != nil {
		t.Fatalf("Not a description of the event: %q", response.Body)
	}
	return seen
}

func TestAWorkerThatIsNotPythonIsStartedByItsCommand(t *testing.T) {
	executable := self(t)
	pool := NewPool(Options{
		Command: func(int) []string { return []string{executable} },
		Env:     append(os.Environ(), "DH_SAMPLE_WORKER=fd", "DH_SAMPLE_WORKER_CONCURRENCY=3"),
		Workers: 2, Restart: true, InitTimeout: 20 * time.Second, StopGrace: 2 * time.Second,
	})
	t.Cleanup(func() { pool.Close(context.Background()) }) // nolint: errcheck
	if err := pool.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	// the workers say themselves how many events they take
	if capacity := pool.Capacity(); capacity != 6 {
		t.Errorf("Capacity %d of two workers that take three events each", capacity)
	}
	// each worker was told which one it is: a call goes to the worker with
	// the fewest in flight, so one while the first is busy goes to the other
	whoami := func() any {
		ev := event("/whoami")
		ev.Body, ev.ContentType = []byte{0, 1, 2, 0xff}, "application/octet-stream"
		seen := described(t, invoke(t, pool, ev))
		if seen["body_length"] != float64(4) || seen["content_type"] != "application/octet-stream" || seen["method"] != "GET" {
			t.Errorf("The worker was given %v", seen)
		}
		return seen["worker_id"]
	}
	busy := make(chan struct{})
	go func() {
		defer close(busy)
		ev := event("/sleep")
		ev.Fields = map[string]any{"ms": 400}
		if _, err := pool.Invoke(context.Background(), ev); err != nil {
			t.Errorf("Invoke: %v", err)
		}
	}()
	time.Sleep(100 * time.Millisecond)
	other := whoami()
	<-busy
	if first := whoami(); first != float64(0) || other != float64(1) {
		t.Errorf("Worker ids seen: %v when idle, %v while the first is busy", first, other)
	}
	// six events at the same time, on two workers of three
	began := time.Now()
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ev := event("/sleep")
			ev.Fields = map[string]any{"ms": 300}
			if _, err := pool.Invoke(context.Background(), ev); err != nil {
				t.Errorf("Invoke: %v", err)
			}
		}()
	}
	wg.Wait()
	if elapsed := time.Since(began); elapsed > 550*time.Millisecond {
		t.Errorf("Six events of 300 ms took %s", elapsed)
	}

	// a stream, an error, and the exit when the pool closes
	// the context of a streamed call lasts as long as its stream is read
	streaming := event("/stream")
	streaming.Fields = map[string]any{"count": 3}
	response, err := pool.Invoke(context.Background(), streaming)
	if err != nil {
		t.Fatal(err)
	}
	var streamed []byte
	for chunk := range response.Stream {
		streamed = append(streamed, chunk...)
	}
	if string(streamed) != "chunk-0\nchunk-1\nchunk-2\n" {
		t.Errorf("Streamed %q", streamed)
	}
	if failed := invoke(t, pool, event("/fail")); failed.StatusCode != 500 || !strings.Contains(string(failed.Body), "conformance failure") {
		t.Errorf("A failure: %d %q", failed.StatusCode, failed.Body)
	}
	pids := pool.Pids()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool.Close(ctx) // nolint: errcheck
	for _, pid := range pids {
		if syscall.Kill(pid, 0) == nil {
			t.Errorf("Worker %d is still there after Close", pid)
		}
	}
}

func TestAnExternalWorkerIsConnectedTo(t *testing.T) {
	for name, address := range map[string]string{"unix": socketAddress(t), "tcp": tcpAddress(t)} {
		t.Run(name, func(t *testing.T) {
			listening(t, address, "DH_SAMPLE_WORKER_CONCURRENCY=2")
			var started atomic.Int32
			pool, seen, err := connect(t, address, func(o *Options) { o.OnStarted = func() { started.Add(1) } })
			if err != nil {
				t.Fatal(err)
			}
			if state := seen.last(); state.Ready != 1 || state.Total != 1 || state.Connected != 1 {
				t.Errorf("State: %+v", state)
			}
			if started.Load() != 1 || pool.Capacity() != 2 || len(pool.Pids()) != 0 {
				t.Errorf("Started %d times, capacity %d, pids %v", started.Load(), pool.Capacity(), pool.Pids())
			}
			ev := event("/items")
			ev.Headers, ev.Fields = map[string]string{"X-One": "1"}, map[string]any{"a": "b"}
			if got := described(t, invoke(t, pool, ev)); got["path"] != "/items" || fmt.Sprint(got["headers"]) != "map[X-One:1]" || fmt.Sprint(got["fields"]) != "map[a:b]" {
				t.Errorf("The worker was given %v", got)
			}
		})
	}
}

func TestAnExternalWorkerIsWaitedFor(t *testing.T) {
	address := socketAddress(t)
	go func() {
		time.Sleep(300 * time.Millisecond)
		listening(t, address, "DH_SAMPLE_WORKER_INIT_DELAY=200ms")
	}()
	began := time.Now()
	pool, seen, err := connect(t, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(began); elapsed < 400*time.Millisecond {
		t.Errorf("Ready after %s, before the worker was", elapsed)
	}
	// what it waited for is in the readiness: nothing there, then loading
	if details := seen.details(); !strings.Contains(details, "connecting to "+address) || !strings.Contains(details, "loading") {
		t.Errorf("Details: %s", details)
	}
	if response := invoke(t, pool, event("/echo")); response.StatusCode != 200 {
		t.Errorf("Status %d", response.StatusCode)
	}
}

func TestAnExternalWorkerThatRestartsIsConnectedToAgain(t *testing.T) {
	address := tcpAddress(t)
	first := listening(t, address, "DH_SAMPLE_WORKER_CONCURRENCY=2")
	exhausted := make(chan int, 1)
	pool, seen, err := connect(t, address, func(o *Options) { o.OnRestartsExhausted = func(id int) { exhausted <- id } })
	if err != nil {
		t.Fatal(err)
	}
	// the call in flight when its container goes away fails as upstream
	result := make(chan error, 1)
	go func() {
		ev := event("/sleep")
		ev.Fields = map[string]any{"ms": 5000}
		_, err := pool.Invoke(context.Background(), ev)
		result <- err
	}()
	time.Sleep(100 * time.Millisecond)
	first.Process.Kill() // nolint: errcheck
	first.Wait()         // nolint: errcheck
	if err := <-result; !errors.Is(err, core.ErrUpstream) {
		t.Errorf("The call in flight: %v", err)
	}
	eventually(t, "the pool is not ready", func() bool { return pool.Ready(context.Background()) != nil })
	if state := seen.last(); state.Connected != 0 || state.Ready != 0 {
		t.Errorf("State without the worker: %+v", state)
	}
	// a call that comes meanwhile waits its queue time, and no longer
	ctx := core.WithQueueDeadline(context.Background(), time.Now().Add(100*time.Millisecond))
	if _, err := pool.Invoke(ctx, event("/echo")); !errors.Is(err, core.ErrUpstream) {
		t.Errorf("A call while the worker is away: %v", err)
	}

	// several periods later it is back, with another concurrency
	time.Sleep(200 * time.Millisecond)
	listening(t, address, "DH_SAMPLE_WORKER_CONCURRENCY=5")
	eventually(t, "the pool is ready again", func() bool { return pool.Ready(context.Background()) == nil })
	if response := invoke(t, pool, event("/echo")); response.StatusCode != 200 {
		t.Errorf("Status %d", response.StatusCode)
	}
	if pool.Capacity() != 5 {
		t.Errorf("Capacity %d after the worker came back", pool.Capacity())
	}
	// that the worker was away is not why a gateway is not live
	select {
	case <-exhausted:
		t.Error("The restarts of an external worker were counted against the gateway")
	default:
	}
}

func TestAnExternalWorkerHasATimeToBeReady(t *testing.T) {
	// nothing listens
	address := socketAddress(t)
	_, _, err := connect(t, address, func(o *Options) { o.InitTimeout = 200 * time.Millisecond })
	var notReady *NotReadyError
	if !errors.As(err, &notReady) || !strings.Contains(notReady.Detail, "connecting to "+address) || notReady.After < 200*time.Millisecond {
		t.Errorf("Nothing listens: %v", err)
	}

	// a worker that cannot initialise, as often as its container starts it
	failing, executable := socketAddress(t), self(t)
	stop, ended := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		for {
			select {
			case <-stop:
				return
			default:
			}
			command := exec.Command(executable)
			command.Env = append(os.Environ(), "DH_SAMPLE_WORKER="+failing, "DH_SAMPLE_WORKER_INIT_FAILS=1")
			command.Start() // nolint: errcheck
			exited := make(chan struct{})
			go func() {
				command.Wait() // nolint: errcheck
				close(exited)
			}()
			select {
			case <-exited:
			case <-stop:
				command.Process.Kill() // nolint: errcheck
				<-exited
				return
			}
		}
	}()
	_, _, err = connect(t, failing, func(o *Options) { o.InitTimeout = 1500 * time.Millisecond })
	close(stop)
	<-ended
	if !errors.As(err, &notReady) || !strings.Contains(notReady.Detail, "the worker failed to initialise: the sample worker was told to fail") {
		t.Errorf("A worker that cannot initialise: %v", err)
	}

	// a worker of another version of the protocol
	address = socketAddress(t)
	listening(t, address, "DH_SAMPLE_WORKER_VERSION=7")
	_, _, err = connect(t, address, func(o *Options) { o.InitTimeout = 500 * time.Millisecond })
	if !errors.As(err, &notReady) || !strings.Contains(notReady.Detail, "protocol version 7") {
		t.Errorf("Another version: %v", err)
	}
}

func TestClosingThePoolLeavesAnExternalWorkerRunning(t *testing.T) {
	address := socketAddress(t)
	process := listening(t, address)
	pool, _, err := connect(t, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	invoke(t, pool, event("/echo"))
	began := time.Now()
	if err := pool.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(began); elapsed > time.Second {
		t.Errorf("Close took %s", elapsed)
	}
	if _, err := pool.Invoke(context.Background(), event("/echo")); !errors.Is(err, core.ErrShutdown) {
		t.Errorf("A call after Close: %v", err)
	}
	// the gateway that comes next, after a restart of its own, finds it
	time.Sleep(100 * time.Millisecond)
	if syscall.Kill(process.Process.Pid, 0) != nil {
		t.Fatal("The worker is gone with the gateway")
	}
	again, _, err := connect(t, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	if response := invoke(t, again, event("/echo")); response.StatusCode != 200 {
		t.Errorf("Status %d", response.StatusCode)
	}
}

func TestTheAddressOfAnExternalWorker(t *testing.T) {
	for address, wrong := range map[string]string{
		"unix:///run/worker.sock": "",
		"tcp://127.0.0.1:7000":    "",
		"tcp://localhost:7000":    "",
		"tcp://[::1]:7000":        "",
		"tcp://10.0.0.5:7000":     "not a loopback address",
		"tcp://worker.default:70": "not a loopback address",
		"unix://relative/path":    "must be absolute",
		"tcp://127.0.0.1":         "unix:///path or tcp://host:port",
		"http://127.0.0.1:7000":   "unix:///path or tcp://host:port",
		"/run/worker.sock":        "unix:///path or tcp://host:port",
		"tcp://:7000":             "unix:///path or tcp://host:port",
	} {
		err := CheckAddress(address, false)
		if (wrong == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), wrong)) {
			t.Errorf("%s: %v, want %q", address, err, wrong)
		}
	}
	if err := CheckAddress("tcp://10.0.0.5:7000", true); err != nil {
		t.Errorf("A remote address that is allowed: %v", err)
	}
	// an address that cannot be read is said at the start
	pool := NewPool(Options{Address: "worker.sock"})
	if err := pool.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "unix:///path or tcp://host:port") {
		t.Errorf("Start: %v", err)
	}
}
