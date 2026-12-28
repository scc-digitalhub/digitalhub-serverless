// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
		"tcp://127.0.0.1:abc":     "a number from 1 to 65535",
		"tcp://127.0.0.1:99999":   "a number from 1 to 65535",
		"tcp://127.0.0.1:0":       "a number from 1 to 65535",
		"unix:///":                "names a file",
		"unix:///run/dh/":         "names a file",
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

// scripted is a worker of the test's own making: it listens at address,
// says it is ready for as many events as concurrency says, and then does
// what serve says with each connection.
func scripted(t *testing.T, address string, concurrency int, serve func(conn net.Conn, frames *bufio.Reader)) {
	t.Helper()
	network, where, _ := strings.Cut(address, "://")
	listener, err := net.Listen(network, where)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				frames := bufio.NewReader(conn)
				if _, _, err := readFrame(frames, DefaultMaxFrameSize); err != nil {
					return
				}
				writeFrame(conn, map[string]any{"t": "ready", "v": ProtocolVersion, "pid": 1, "concurrency": concurrency}, nil) // nolint: errcheck
				serve(conn, frames)
			}()
		}
	}()
}

// idOf reads the id of the next event the gateway sends.
func idOf(frames *bufio.Reader) (string, error) {
	for {
		raw, _, err := readFrame(frames, DefaultMaxFrameSize)
		if err != nil {
			return "", err
		}
		var header struct{ T, ID string }
		json.Unmarshal(raw, &header) // nolint: errcheck
		if header.T == frameEvent {
			return header.ID, nil
		}
	}
}

func TestAWorkerThatStopsReadingHoldsNoCallPastItsDeadline(t *testing.T) {
	address := socketAddress(t)
	// ready, and then nothing: frozen, or on a host that is gone
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	scripted(t, address, 4, func(net.Conn, *bufio.Reader) { <-release })
	pool, _, err := connect(t, address, func(o *Options) { o.StallTimeout = 500 * time.Millisecond })
	if err != nil {
		t.Fatal(err)
	}

	// an event that does not fit what the connection holds: its write waits
	// for a reader that never comes
	large := event("/large")
	large.Body = make([]byte, 32<<20)
	first := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		_, err := pool.Invoke(ctx, large)
		first <- err
	}()
	// a call that comes while that one writes waits for the connection, and
	// no longer than its own time
	time.Sleep(50 * time.Millisecond)
	began := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := pool.Invoke(ctx, event("/small")); !errors.Is(err, core.ErrTimeout) {
		t.Errorf("The call that waited to write: %v", err)
	}
	if elapsed := time.Since(began); elapsed > time.Second {
		t.Errorf("A call with 200 ms waited %s for the connection", elapsed)
	}
	select {
	case err := <-first:
		if !errors.Is(err, core.ErrTimeout) {
			t.Errorf("The call whose write was blocked: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("A call with 300 ms is still writing after 3 s")
	}
	// The rest of the frame is written behind the call, for a worker that
	// is only slow. This one takes nothing at all: when that has lasted
	// the stall timeout, the connection is given up and made anew.
	eventually(t, "the gateway connected again", func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		// the event is written whole to the new connection, and waits for
		// an answer that this worker never gives
		_, err := pool.Invoke(ctx, event("/small"))
		return errors.Is(err, core.ErrTimeout) && pool.Ready(context.Background()) == nil
	})
}

func TestAWorkerThatStopsReadingDoesNotKeepTheGatewayFromStopping(t *testing.T) {
	address := socketAddress(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	scripted(t, address, 4, func(net.Conn, *bufio.Reader) { <-release })
	pool, _, err := connect(t, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	// a client without a deadline, whose event the worker does not take
	large := event("/large")
	large.Body = make([]byte, 32<<20)
	blocked := make(chan error, 1)
	go func() {
		_, err := pool.Invoke(context.Background(), large)
		blocked <- err
	}()
	time.Sleep(100 * time.Millisecond)

	began := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	pool.Close(ctx) // nolint: errcheck
	if elapsed := time.Since(began); elapsed > 2*time.Second {
		t.Errorf("Close, with a second, took %s", elapsed)
	}
	select {
	case err := <-blocked:
		if !errors.Is(err, core.ErrShutdown) && !errors.Is(err, core.ErrUpstream) {
			t.Errorf("The call that was writing when the gateway stopped: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("The write is still blocked after the pool was closed")
	}
}

func TestAStreamThatIsNotReadHoldsNoOtherCall(t *testing.T) {
	address := socketAddress(t)
	cancelled := make(chan string, 1)
	// The first event is answered with a stream that never ends, as fast as
	// it can be written; every other one at once. What the gateway says
	// after the events is read too.
	scripted(t, address, 2, func(conn net.Conn, frames *bufio.Reader) {
		var writing sync.Mutex
		send := func(header map[string]any, body []byte) error {
			writing.Lock()
			defer writing.Unlock()
			_, err := writeFrame(conn, header, body)
			return err
		}
		streaming := ""
		for {
			raw, _, err := readFrame(frames, DefaultMaxFrameSize)
			if err != nil {
				return
			}
			var header struct{ T, ID string }
			json.Unmarshal(raw, &header) // nolint: errcheck
			switch {
			case header.T == frameCancel:
				select {
				case cancelled <- header.ID:
				default:
				}
			case header.T != frameEvent:
			case streaming == "":
				streaming = header.ID
				go func() {
					chunk := make([]byte, 64<<10)
					head := map[string]any{"t": "chunk", "id": streaming, "status": 200, "content_type": "application/octet-stream"}
					for send(head, chunk) == nil {
						head = map[string]any{"t": "chunk", "id": streaming}
					}
				}()
			default:
				send(map[string]any{"t": "response", "id": header.ID, "status": 200}, []byte("answered")) // nolint: errcheck
			}
		}
	})
	pool, _, err := connect(t, address, func(o *Options) { o.StreamBacklog = 1 << 20 })
	if err != nil {
		t.Fatal(err)
	}
	slow, err := pool.Invoke(context.Background(), event("/stream"))
	if err != nil || slow.Stream == nil {
		t.Fatalf("The stream: %v, %v", slow, err)
	}
	// nobody reads it, and megabytes of it arrive: the other calls on the
	// connection are answered all the same
	for range 20 {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		response, err := pool.Invoke(ctx, event("/other"))
		cancel()
		if err != nil || string(response.Body) != "answered" {
			t.Fatalf("A call next to a stream that is not read: %v, %v", response, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// the stream that fell behind is ended, with what says why, and the
	// worker is told to stop producing it
	select {
	case id := <-cancelled:
		if id == "" {
			t.Error("A cancel without an id")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("The worker was not told to stop a stream that nobody reads")
	}
	read := 0
	deadline := time.After(5 * time.Second)
reading:
	for {
		select {
		case chunk, more := <-slow.Stream:
			if !more {
				break reading
			}
			read += len(chunk)
		case <-deadline:
			t.Fatal("The stream that was ended is still open")
		}
	}
	if err := slow.StreamErr(); !errors.Is(err, ErrSlowReader) {
		t.Errorf("The stream ended with %v after %d bytes", err, read)
	}
	if read > 2<<20 {
		t.Errorf("%d bytes of the stream were kept for a reader that was not there, with a bound of 1 MiB", read)
	}
}

func TestAStreamThatIsReadInTimeIsWhole(t *testing.T) {
	// on a worker that takes several events, through the queue of the stream
	address := socketAddress(t)
	listening(t, address, "DH_SAMPLE_WORKER_CONCURRENCY=4")
	pool, _, err := connect(t, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ev := event("/stream")
			ev.Fields = map[string]any{"count": 2000}
			response, err := pool.Invoke(context.Background(), ev)
			if err != nil {
				t.Errorf("Invoke: %v", err)
				return
			}
			var streamed strings.Builder
			for chunk := range response.Stream {
				streamed.Write(chunk)
			}
			lines := strings.Split(strings.TrimSuffix(streamed.String(), "\n"), "\n")
			if len(lines) != 2000 || lines[0] != "chunk-0" || lines[1999] != "chunk-1999" || response.StreamErr() != nil {
				t.Errorf("%d chunks, from %q to %q, %v", len(lines), lines[0], lines[len(lines)-1], response.StreamErr())
			}
		}()
	}
	wg.Wait()
}

func TestTheLastStateReportedIsTheLastState(t *testing.T) {
	// a worker that is loaded answers hello at once: "ready" follows
	// "starting" closely, from another goroutine
	address := socketAddress(t)
	listening(t, address)
	var mu sync.Mutex
	var last State
	pool, _, err := connect(t, address, func(o *Options) {
		o.OnState = func(state State) {
			if state.Connected == 1 && state.Ready == 0 {
				time.Sleep(100 * time.Millisecond) // the report of the older state is slow
			}
			mu.Lock()
			last = state
			mu.Unlock()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if last.Ready != 1 || pool.Ready(context.Background()) != nil {
		t.Errorf("The pool is ready, and the last state reported is %+v", last)
	}
}

func TestWhyAConnectionWasOfNoUseIsKept(t *testing.T) {
	// a worker that sends what is not a frame: it is the gateway that
	// closes, and says so
	address := socketAddress(t)
	scripted(t, address, 1, func(conn net.Conn, frames *bufio.Reader) {
		conn.Write([]byte{0, 0, 0, 0, 0, 0, 0, 0}) // nolint: errcheck
		io.Copy(io.Discard, frames)                // nolint: errcheck
	})
	pool, seen, err := connect(t, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the invalid frame is in the readiness", func() bool {
		return strings.Contains(seen.details(), "the worker sent an invalid frame, and the gateway closed the connection")
	})
	pool.Close(context.Background()) // nolint: errcheck

	// a worker that says why it cannot serve, and is then gone: what the
	// gateway waits for next does not hide it
	address = socketAddress(t)
	command := exec.Command(self(t))
	command.Env = append(os.Environ(), "DH_SAMPLE_WORKER="+address, "DH_SAMPLE_WORKER_INIT_FAILS=1")
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer command.Wait() // nolint: errcheck
	_, _, err = connect(t, address, func(o *Options) { o.InitTimeout = 800 * time.Millisecond })
	var notReady *NotReadyError
	if !errors.As(err, &notReady) || !strings.Contains(notReady.Detail, "connecting to "+address) ||
		!strings.Contains(notReady.Detail, "(before that: the worker failed to initialise: the sample worker was told to fail)") {
		t.Errorf("At the end of the wait: %v", err)
	}
}

// slowReader is a worker that takes two events at a time and reads the
// connection only between long pauses: alive, and busy. It answers each
// event when it has read it, and notes the cancels.
type slowReader struct {
	connections atomic.Int32
	cancelled   chan string
	events      chan int // the size of the body of each event read
}

func (w *slowReader) serve(pause time.Duration) func(conn net.Conn, frames *bufio.Reader) {
	return func(conn net.Conn, frames *bufio.Reader) {
		w.connections.Add(1)
		for {
			raw, body, err := readFrame(frames, DefaultMaxFrameSize)
			if err != nil {
				return
			}
			var header struct{ T, ID, Path string }
			json.Unmarshal(raw, &header) // nolint: errcheck
			switch header.T {
			case frameCancel:
				w.cancelled <- header.ID
			case frameEvent:
				w.events <- len(body)
				if header.Path == "/busy" {
					time.Sleep(pause) // blocking code: nothing is read meanwhile
				}
				writeFrame(conn, map[string]any{"t": "response", "id": header.ID, "status": 200}, []byte("done "+header.Path)) // nolint: errcheck
			}
		}
	}
}

func TestAClientThatLeavesWhileItsEventIsWrittenCostsNobodyElse(t *testing.T) {
	address := socketAddress(t)
	worker := &slowReader{cancelled: make(chan string, 8), events: make(chan int, 8)}
	scripted(t, address, 2, worker.serve(700*time.Millisecond))
	pool, _, err := connect(t, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	// one call keeps the worker busy, and from reading
	busy := make(chan *core.Response, 1)
	go func() {
		response, err := pool.Invoke(context.Background(), event("/busy"))
		if err != nil {
			t.Errorf("The call that was in flight: %v", err)
		}
		busy <- response
	}()
	if size := <-worker.events; size != 0 {
		t.Fatalf("The worker read an event of %d bytes", size)
	}
	// another client sends megabytes, more than the connection holds, and
	// leaves before the worker has read them
	large := event("/large")
	large.Body = make([]byte, 8<<20)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	began := time.Now()
	if _, err := pool.Invoke(ctx, large); !errors.Is(err, context.Canceled) {
		t.Errorf("The call of the client that left: %v", err)
	}
	if elapsed := time.Since(began); elapsed > 400*time.Millisecond {
		t.Errorf("The client that left was held for %s", elapsed)
	}
	// the call that was in flight is answered: the worker was only busy
	select {
	case response := <-busy:
		if response == nil || string(response.Body) != "done /busy" {
			t.Errorf("The call that was in flight: %v", response)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("The call that was in flight was not answered")
	}
	// The worker got the event whole, and after it the word that nobody
	// waits for it, on the same connection as before.
	select {
	case size := <-worker.events:
		if size != 8<<20 {
			t.Errorf("The worker read %d bytes of an event of 8 MiB", size)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("The rest of the event was not written")
	}
	select {
	case id := <-worker.cancelled:
		if id != large.ID {
			t.Errorf("Cancelled: %q", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("The worker was not told that the client left")
	}
	if worker.connections.Load() != 1 {
		t.Errorf("The gateway connected %d times: the worker was given up", worker.connections.Load())
	}
	// and the place of that event is free again when the worker answered it
	for range 2 {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		response, err := pool.Invoke(ctx, event("/after"))
		cancel()
		if err != nil || string(response.Body) != "done /after" {
			t.Errorf("A call after it: %v, %v", response, err)
		}
		<-worker.events
	}

	// a deadline that passes during the write is no different
	go pool.Invoke(context.Background(), event("/busy")) // nolint: errcheck
	<-worker.events
	late := event("/late")
	late.Body = make([]byte, 8<<20)
	timed, done := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer done()
	if _, err := pool.Invoke(timed, late); !errors.Is(err, core.ErrTimeout) {
		t.Errorf("The call whose deadline passed: %v", err)
	}
	if size := <-worker.events; size != 8<<20 {
		t.Errorf("The worker read %d bytes of the event whose call timed out", size)
	}
	if worker.connections.Load() != 1 || pool.Ready(context.Background()) != nil {
		t.Errorf("After a deadline during a write: %d connections, ready: %v", worker.connections.Load(), pool.Ready(context.Background()))
	}
}

func TestAClientThatLeavesDoesNotEndAPythonWorker(t *testing.T) {
	// an async function that blocks its loop: while it runs, the worker
	// reads nothing, and an event of megabytes waits to be written
	pool := startPool(t, "sample:async_blocking", func(o *Options) { o.MaxFrameSize = -2 })
	pids := pool.Pids()
	busy := make(chan error, 1)
	go func() {
		ev := event("/busy")
		ev.Fields = map[string]any{"seconds": 1.0}
		response, err := pool.Invoke(context.Background(), ev)
		if err == nil && string(response.Body) != "blocked /busy" {
			err = fmt.Errorf("answered %q", response.Body)
		}
		busy <- err
	}()
	time.Sleep(200 * time.Millisecond)
	for range 3 {
		large := event("/large")
		large.Body = make([]byte, 8<<20)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		_, err := pool.Invoke(ctx, large)
		cancel()
		if err == nil {
			t.Error("A call was answered by a worker that reads nothing")
		}
	}
	if err := <-busy; err != nil {
		t.Errorf("The call that was in flight: %v", err)
	}
	if after := pool.Pids(); len(after) != 1 || after[0] != pids[0] {
		t.Errorf("The worker was replaced: %v, then %v", pids, after)
	}
	if response := invoke(t, pool, event("/after")); string(response.Body) != "blocked /after" {
		t.Errorf("A call after it: %q", response.Body)
	}
}

func TestAClientThatLeavesDoesNotEndTheWriteOfAnother(t *testing.T) {
	// calls that are given up within microseconds, next to calls that have
	// all the time: the end of one must not reach the write of the next
	address := socketAddress(t)
	listening(t, address, "DH_SAMPLE_WORKER_CONCURRENCY=8")
	pool, _, err := connect(t, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	var failed, patient atomic.Int64
	var first atomic.Value
	stop := time.Now().Add(2 * time.Second)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(2)
		go func() { // given up at once, or nearly
			defer wg.Done()
			for index := 0; time.Now().Before(stop); index++ {
				ctx, cancel := context.WithCancel(context.Background())
				go func() {
					time.Sleep(time.Duration(index%60) * time.Microsecond)
					cancel()
				}()
				pool.Invoke(ctx, event("/echo")) // nolint: errcheck
				cancel()
			}
		}()
		go func() { // no deadline at all
			defer wg.Done()
			for time.Now().Before(stop) {
				patient.Add(1)
				if _, err := pool.Invoke(context.Background(), event("/echo")); err != nil {
					failed.Add(1)
					first.CompareAndSwap(nil, err)
				}
			}
		}()
	}
	wg.Wait()
	if failed.Load() != 0 {
		t.Errorf("%d of %d calls without a deadline failed, the first with: %v", failed.Load(), patient.Load(), first.Load())
	}
	if patient.Load() < 1000 {
		t.Errorf("Only %d calls were made", patient.Load())
	}
}

func TestAStreamThatWasCutLeavesNothingBehindWhenItsReaderLeaves(t *testing.T) {
	address := socketAddress(t)
	// every event is answered with a megabyte and a half in chunks, and an end
	scripted(t, address, 4, func(conn net.Conn, frames *bufio.Reader) {
		var writing sync.Mutex
		for {
			raw, _, err := readFrame(frames, DefaultMaxFrameSize)
			if err != nil {
				return
			}
			var header struct{ T, ID string }
			json.Unmarshal(raw, &header) // nolint: errcheck
			if header.T != frameEvent {
				continue
			}
			go func() {
				writing.Lock()
				defer writing.Unlock()
				head := map[string]any{"t": "chunk", "id": header.ID, "status": 200}
				for range 24 {
					writeFrame(conn, head, make([]byte, 64<<10)) // nolint: errcheck
					head = map[string]any{"t": "chunk", "id": header.ID}
				}
				writeFrame(conn, map[string]any{"t": "end", "id": header.ID}, nil) // nolint: errcheck
			}()
		}
	})
	// some streams are cut for a reader that is behind (a bound of 256 KiB),
	// the others end as they should (a bound that holds all of them)
	for name, backlog := range map[string]int{"cut": 256 << 10, "ended": 8 << 20} {
		pool, _, err := connect(t, address, func(o *Options) { o.StreamBacklog = backlog })
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
		before := runtime.NumGoroutine()
		for range 30 {
			ctx, cancel := context.WithCancel(context.Background())
			response, err := pool.Invoke(ctx, event("/stream"))
			if err != nil || response.Stream == nil {
				t.Fatalf("%s: the stream: %v, %v", name, response, err)
			}
			<-response.Stream // one chunk, and then the reader reads no more
			time.Sleep(20 * time.Millisecond)
			if name == "cut" {
				select {
				case <-response.StreamCut:
				case <-time.After(2 * time.Second):
					t.Fatalf("The stream was not cut")
				}
			}
			cancel() // and leaves
		}
		// what passed the chunks on has stopped waiting for the readers
		eventually(t, name+": nothing is left of the streams", func() bool { return runtime.NumGoroutine() <= before+2 })
		pool.Close(context.Background()) // nolint: errcheck
	}
}

func TestCallsGivenUpWhileTheyAreWrittenDoNotReloadTheFunction(t *testing.T) {
	// a plain function, one event at a time, and clients that send
	// megabytes and leave within milliseconds, again and again
	pool := startPool(t, "sample:handler", nil)
	pids := pool.Pids()
	stop := time.Now().Add(2 * time.Second)
	given := 0
	for index := 0; time.Now().Before(stop); index++ {
		large := event("/large")
		large.Body, large.ContentType = make([]byte, 8<<20), "application/octet-stream"
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(index%8)*time.Millisecond+500*time.Microsecond)
		if _, err := pool.Invoke(ctx, large); err != nil {
			given++
		}
		cancel()
	}
	if given == 0 {
		t.Fatal("No call was given up")
	}
	if after := pool.Pids(); len(after) != 1 || after[0] != pids[0] {
		t.Errorf("The worker was replaced after %d calls were given up: %v, then %v", given, pids, after)
	}
	if response := invoke(t, pool, event("/")); response.StatusCode != 200 {
		t.Errorf("A call after them: %d", response.StatusCode)
	}
}

func TestHowLongAWorkerThatReadsNothingIsWaitedFor(t *testing.T) {
	// A worker busy for longer than the stall timeout is taken for frozen
	// by the first call that waits to be written to it. The time is to be
	// set above what its blocking code takes, or to never.
	for name, c := range map[string]struct {
		stall    time.Duration
		survives bool
	}{
		"shorter than the worker is busy": {200 * time.Millisecond, false},
		"longer":                          {5 * time.Second, true},
		"never":                           {NoStallTimeout, true},
	} {
		t.Run(name, func(t *testing.T) {
			address := socketAddress(t)
			worker := &slowReader{cancelled: make(chan string, 8), events: make(chan int, 8)}
			scripted(t, address, 2, worker.serve(800*time.Millisecond))
			pool, _, err := connect(t, address, func(o *Options) { o.StallTimeout = c.stall })
			if err != nil {
				t.Fatal(err)
			}
			busy := make(chan error, 1)
			go func() {
				_, err := pool.Invoke(context.Background(), event("/busy"))
				busy <- err
			}()
			<-worker.events
			large := event("/large")
			large.Body = make([]byte, 8<<20)
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			pool.Invoke(ctx, large) // nolint: errcheck
			cancel()
			err = <-busy
			if c.survives && (err != nil || worker.connections.Load() != 1) {
				t.Errorf("The call in flight: %v, on %d connections", err, worker.connections.Load())
			}
			if !c.survives && !errors.Is(err, core.ErrUpstream) {
				t.Errorf("The call in flight on a worker taken for frozen: %v", err)
			}
		})
	}
}
