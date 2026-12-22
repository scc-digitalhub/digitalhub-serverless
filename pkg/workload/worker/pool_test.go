// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
)

var eventCounter atomic.Int64

func event(path string) *core.Event {
	return &core.Event{
		ID: fmt.Sprintf("test-%d", eventCounter.Add(1)), Interface: "http", Name: "http",
		Method: "GET", Path: path, Timestamp: time.Now(),
	}
}

// startPool starts a pool of Python workers running a handler of
// py/tests/handlers.
func startPool(t *testing.T, handler string, change func(*Options)) *Pool {
	t.Helper()
	python := testPython(t)
	packages := pythonPackageDir(t)
	env := append(os.Environ(),
		"DH_PYTHON="+python,
		"PYTHONPATH="+packages+string(os.PathListSeparator)+filepath.Join(packages, "tests", "handlers"))
	opts := Options{Env: env, Workers: 1, Restart: true, InitTimeout: 30 * time.Second, StopGrace: 2 * time.Second}
	concurrency := 1
	if change != nil {
		change(&opts)
		if opts.MaxFrameSize < 0 { // a test's way to ask for concurrency
			concurrency, opts.MaxFrameSize = -opts.MaxFrameSize, 0
		}
	}
	opts.Command = PythonWorkerCommand(env, handler, concurrency)
	pool := NewPool(opts)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		pool.Close(ctx) // nolint: errcheck
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("The pool did not start: %v", err)
	}
	return pool
}

func invoke(t *testing.T, pool *Pool, ev *core.Event) *core.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	response, err := pool.Invoke(ctx, ev)
	if err != nil {
		t.Fatalf("Invoke failed: %v", err)
	}
	return response
}

func TestPoolAnswersEvents(t *testing.T) {
	var states []State
	var mu sync.Mutex
	pool := startPool(t, "sample:handler", func(o *Options) {
		o.Workers = 2
		o.OnState = func(s State) { mu.Lock(); states = append(states, s); mu.Unlock() }
	})
	if state := pool.State(); state.Ready != 2 || state.Total != 2 || pool.Capacity() != 2 {
		t.Fatalf("Unexpected state %+v, capacity %d", state, pool.Capacity())
	}
	mu.Lock()
	sawInit := false
	for _, state := range states {
		sawInit = sawInit || strings.Contains(state.Detail, "init_context in")
	}
	mu.Unlock()
	if !sawInit {
		t.Errorf("Expected a state that reports init_context, got %+v", states)
	}

	post := event("/")
	post.Method, post.ContentType, post.Body = "POST", "application/json", []byte(`{"a": 1}`)
	response := invoke(t, pool, post)
	if response.StatusCode != 200 || response.ContentType != "application/json" ||
		!strings.Contains(string(response.Body), `"body_type": "dict"`) || !strings.Contains(string(response.Body), `"method": "POST"`) {
		t.Errorf("Unexpected response: %d %s %s", response.StatusCode, response.ContentType, response.Body)
	}
	// a nil body is "no body", an empty one is an empty body
	if response := invoke(t, pool, event("/")); !strings.Contains(string(response.Body), `"body_type": "NoneType"`) {
		t.Errorf("Expected no body: %s", response.Body)
	}
	empty := event("/")
	empty.Body = []byte{}
	if response := invoke(t, pool, empty); !strings.Contains(string(response.Body), `"body_type": "bytes"`) {
		t.Errorf("Expected an empty body: %s", response.Body)
	}
	if err := pool.Ready(context.Background()); err != nil {
		t.Errorf("Expected the pool to be ready: %v", err)
	}
}

func TestPoolReportsHandlerErrorsAsResponses(t *testing.T) {
	pool := startPool(t, "sample:handler", nil)
	response := invoke(t, pool, event("/raise"))
	if response.StatusCode != 500 || response.ContentType != "text/plain" ||
		!strings.HasPrefix(string(response.Body), `Exception caught in handler - "boom": Traceback`) {
		t.Errorf("Unexpected response: %d %s %.80s", response.StatusCode, response.ContentType, response.Body)
	}
	if response := invoke(t, pool, event("/")); response.StatusCode != 200 {
		t.Errorf("The worker did not go on after an error: %d", response.StatusCode)
	}
}

func TestPoolStreamsGenerators(t *testing.T) {
	pool := startPool(t, "sample:handler", nil)
	// the context of a streamed call has to live as long as the stream is read
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	response, err := pool.Invoke(ctx, event("/stream"))
	if err != nil {
		t.Fatal(err)
	}
	if response.Stream == nil || response.StatusCode != 200 {
		t.Fatalf("Expected a stream, got %+v", response)
	}
	var body []byte
	for chunk := range response.Stream {
		body = append(body, chunk...)
	}
	if string(body) != "one,two" || response.StreamErr() != nil {
		t.Errorf("Unexpected stream %q, error %v", body, response.StreamErr())
	}
	// the slot is free again
	if response := invoke(t, pool, event("/")); response.StatusCode != 200 {
		t.Errorf("Unexpected status after a stream: %d", response.StatusCode)
	}
}

func TestPoolRunsOneEventPerWorkerAtATime(t *testing.T) {
	pool := startPool(t, "sample:handler", func(o *Options) { o.Workers = 2 })
	begin := time.Now()
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			invoke(t, pool, event("/slow")) // 200 ms each
		}()
	}
	wg.Wait()
	// four events of 200 ms on two workers take two rounds
	if elapsed := time.Since(begin); elapsed < 380*time.Millisecond || elapsed > 3*time.Second {
		t.Errorf("Expected about 400 ms, got %s", elapsed)
	}
}

func TestPoolInterleavesEventsOfAnAsyncHandler(t *testing.T) {
	pool := startPool(t, "sample:async_handler", func(o *Options) { o.MaxFrameSize = -8 })
	if pool.Capacity() != 8 {
		t.Fatalf("Expected a capacity of 8, got %d", pool.Capacity())
	}
	begin := time.Now()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ev := event("/sleep")
			ev.Fields = map[string]any{"sleep": 0.3}
			invoke(t, pool, ev)
		}()
	}
	wg.Wait()
	if elapsed := time.Since(begin); elapsed > 1500*time.Millisecond {
		t.Errorf("Eight events of 300 ms should overlap, took %s", elapsed)
	}
}

func TestPoolCancelsAnAbandonedCall(t *testing.T) {
	pool := startPool(t, "sample:async_handler", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	long := event("/long")
	long.Fields = map[string]any{"sleep": 30}
	if _, err := pool.Invoke(ctx, long); !errors.Is(err, core.ErrTimeout) {
		t.Fatalf("Expected a timeout, got %v", err)
	}
	// the cancelled handler frees the only slot well before its 30 s
	begin := time.Now()
	if response := invoke(t, pool, event("/next")); string(response.Body) != "async /next" {
		t.Errorf("Unexpected response %q", response.Body)
	}
	if time.Since(begin) > 5*time.Second {
		t.Error("The slot was not freed by the cancellation")
	}
}

func TestPoolRestartsAWorkerThatDies(t *testing.T) {
	pool := startPool(t, "sample:handler", nil)
	pids := pool.Pids()
	if len(pids) != 1 {
		t.Fatalf("Expected one worker, got %v", pids)
	}
	// kill the worker while it handles an event
	result := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, err := pool.Invoke(ctx, event("/slow"))
		result <- err
	}()
	time.Sleep(50 * time.Millisecond)
	syscall.Kill(pids[0], syscall.SIGKILL) // nolint: errcheck
	if err := <-result; !errors.Is(err, core.ErrUpstream) {
		t.Errorf("Expected the call in flight to fail as upstream, got %v", err)
	}
	// the next call waits for the restarted worker
	response := invoke(t, pool, event("/"))
	if response.StatusCode != 200 {
		t.Errorf("Unexpected status after the restart: %d", response.StatusCode)
	}
	if again := pool.Pids(); len(again) != 1 || again[0] == pids[0] {
		t.Errorf("Expected a new worker process, had %v, have %v", pids, again)
	}
}

func TestPoolReportsAWorkerThatIsNotRestarted(t *testing.T) {
	exited := make(chan int, 1)
	pool := startPool(t, "sample:handler", func(o *Options) {
		o.Restart = false
		o.OnExit = func(_, exitCode int) { exited <- exitCode }
	})
	syscall.Kill(pool.Pids()[0], syscall.SIGTERM) // nolint: errcheck
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("The exit of the worker was not reported")
	}
	if err := pool.Ready(context.Background()); err == nil {
		t.Error("Expected the pool not to be ready")
	}
}

func TestPoolStartFailsWhenInitialisationFails(t *testing.T) {
	python := testPython(t)
	packages := pythonPackageDir(t)
	env := append(os.Environ(), "DH_PYTHON="+python,
		"PYTHONPATH="+packages+string(os.PathListSeparator)+filepath.Join(packages, "tests", "handlers"))
	for handler, expected := range map[string]string{
		"broken_init:handler":    "init failed",
		"sample:missing":         "missing",
		"no_such_module:handler": "no_such_module",
	} {
		pool := NewPool(Options{Env: env, Workers: 1, Command: PythonWorkerCommand(env, handler, 1), StopGrace: time.Second})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := pool.Start(ctx)
		cancel()
		var initErr *InitError
		if !errors.As(err, &initErr) || !strings.Contains(initErr.Message, expected) {
			t.Errorf("%s: expected an initialisation error mentioning %q, got %v", handler, expected, err)
		}
		pool.Close(context.Background()) // nolint: errcheck
	}
}

func TestPoolCloseStopsTheWorkers(t *testing.T) {
	pool := startPool(t, "sample:handler", func(o *Options) { o.Workers = 2 })
	pids := pool.Pids()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := pool.Close(ctx); err != nil {
		t.Fatal(err)
	}
	for _, pid := range pids {
		if err := syscall.Kill(pid, 0); err == nil {
			t.Errorf("Worker %d is still running", pid)
		}
	}
	if _, err := pool.Invoke(context.Background(), event("/")); !errors.Is(err, core.ErrShutdown) {
		t.Errorf("Expected a shutdown error after Close, got %v", err)
	}
}
