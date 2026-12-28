// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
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

// sleepEvent is a call to a plain handler that sleeps and cannot be cancelled.
func sleepEvent(seconds float64) *core.Event {
	ev := event("/sleep")
	ev.Fields = map[string]any{"seconds": seconds}
	return ev
}

func TestPoolBoundsTheWaitForABusyWorker(t *testing.T) {
	pool := startPool(t, "sample:handler", nil)

	// the caller gives up on a 2 s call after 200 ms: the worker stays busy
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := pool.Invoke(ctx, sleepEvent(2)); !errors.Is(err, core.ErrTimeout) {
		t.Fatalf("Expected a timeout, got %v", err)
	}

	// a call that may queue for 300 ms is rejected as busy when they pass
	begin := time.Now()
	queued := core.WithQueueDeadline(context.Background(), begin.Add(300*time.Millisecond))
	if _, err := pool.Invoke(queued, event("/")); !errors.Is(err, core.ErrBusy) {
		t.Fatalf("Expected busy at the queue deadline, got %v", err)
	}
	if waited := time.Since(begin); waited < 250*time.Millisecond || waited > time.Second {
		t.Errorf("Expected to wait about 300 ms, waited %s", waited)
	}

	// a call that may not wait is rejected at once
	begin = time.Now()
	if _, err := pool.Invoke(core.WithQueueDeadline(context.Background(), begin), event("/")); !errors.Is(err, core.ErrBusy) {
		t.Fatalf("Expected busy without waiting, got %v", err)
	}
	if waited := time.Since(begin); waited > 200*time.Millisecond {
		t.Errorf("Expected no wait, waited %s", waited)
	}

	// a call that may queue long enough is served when the worker is free
	patient := core.WithQueueDeadline(context.Background(), time.Now().Add(10*time.Second))
	if response, err := pool.Invoke(patient, event("/")); err != nil || response.StatusCode != 200 {
		t.Errorf("Expected the patient call to be served: %+v, %v", response, err)
	}
}

func TestPoolRejectsACallWhenNoWorkerIsReady(t *testing.T) {
	exited := make(chan struct{}, 1)
	pool := startPool(t, "sample:handler", func(o *Options) {
		o.Restart = false
		o.OnExit = func(int, int) { exited <- struct{}{} }
	})
	syscall.Kill(pool.Pids()[0], syscall.SIGKILL) // nolint: errcheck
	<-exited
	begin := time.Now()
	ctx := core.WithQueueDeadline(context.Background(), begin.Add(200*time.Millisecond))
	if _, err := pool.Invoke(ctx, event("/")); !errors.Is(err, core.ErrUpstream) {
		t.Errorf("Expected an upstream error when no worker is ready, got %v", err)
	}
	if waited := time.Since(begin); waited > 2*time.Second {
		t.Errorf("The call hung for %s", waited)
	}
}

func TestPoolKeepsBodiesWithinAFrame(t *testing.T) {
	// a frame of 1 MiB + 8 KiB leaves 8 KiB for a body
	pool := startPool(t, "sample:handler", func(o *Options) { o.MaxFrameSize = MaxHeaderSize + 8*1024 })

	large := event("/")
	large.Body = make([]byte, 9*1024)
	if _, err := pool.Invoke(context.Background(), large); !errors.Is(err, core.ErrTooLarge) {
		t.Errorf("Expected a request body over the limit to be refused, got %v", err)
	}

	// an answer over the limit is an error of that call only
	big := event("/big")
	big.Fields = map[string]any{"n": 20000}
	response := invoke(t, pool, big)
	if response.StatusCode != 500 || !strings.Contains(string(response.Body), "does not fit a frame") {
		t.Errorf("Expected a 500 naming the limit, got %d %.120s", response.StatusCode, response.Body)
	}
	pids := pool.Pids()
	fits := event("/big")
	fits.Fields = map[string]any{"n": 8000}
	if response := invoke(t, pool, fits); response.StatusCode != 200 || len(response.Body) != 8000 {
		t.Errorf("Expected the worker to go on: %d, %d bytes", response.StatusCode, len(response.Body))
	}
	if again := pool.Pids(); len(again) != 1 || again[0] != pids[0] {
		t.Errorf("The worker was replaced: had %v, have %v", pids, again)
	}
}

func TestPoolDoesNotRestartAWorkerAfterClose(t *testing.T) {
	pool := startPool(t, "sample:handler", func(o *Options) { o.Workers = 2 })
	for _, pid := range pool.Pids() {
		syscall.Kill(pid, syscall.SIGKILL) // nolint: errcheck
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool.Close(ctx) // nolint: errcheck
	// the restarts that were on their way must find the pool closed
	time.Sleep(1500 * time.Millisecond)
	if pids := pool.Pids(); len(pids) != 0 {
		t.Errorf("Workers were started after Close: %v", pids)
		for _, pid := range pids {
			syscall.Kill(pid, syscall.SIGKILL) // nolint: errcheck
		}
	}
}

func TestPoolReportsWhenItsProcessesAreStarted(t *testing.T) {
	var order []string
	var mu sync.Mutex
	startPool(t, "sample:handler", func(o *Options) {
		o.Workers = 2
		o.OnStarted = func() { mu.Lock(); order = append(order, "started"); mu.Unlock() }
		o.OnState = func(s State) {
			if s.Ready == s.Total {
				mu.Lock()
				order = append(order, "ready")
				mu.Unlock()
			}
		}
	})
	mu.Lock()
	defer mu.Unlock()
	if len(order) < 2 || order[0] != "started" {
		t.Errorf("Expected started before ready, got %v", order)
	}
}

// startPreloaded starts a pool whose workers are forked from one process
// that has loaded a handler of py/tests/handlers. It returns the pool and
// the file in which init_context notes each of its runs.
func startPreloaded(t *testing.T, handler string, concurrency int, change func(*Options), env ...string) (*Pool, string, error) {
	t.Helper()
	python := testPython(t)
	packages := pythonPackageDir(t)
	marker := filepath.Join(t.TempDir(), "inits")
	environment := append(append(os.Environ(),
		"DH_PYTHON="+python, "PRELOAD_MARKER="+marker,
		"PYTHONPATH="+packages+string(os.PathListSeparator)+filepath.Join(packages, "tests", "handlers")), env...)
	opts := Options{
		Env: environment, Workers: 3, Restart: true, InitTimeout: 30 * time.Second, StopGrace: 2 * time.Second,
		Preload: PythonPreloadCommand(environment, handler, concurrency),
	}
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
	return pool, marker, pool.Start(ctx)
}

// inits is how many times init_context ran, by the file it writes to.
func inits(t *testing.T, marker string) int {
	t.Helper()
	data, _ := os.ReadFile(marker)
	return strings.Count(string(data), "init_context in")
}

// seenBy asks every worker of the pool what it is: a call at a time goes to
// the worker with the fewest in flight, so calls held together reach all.
func seenBy(t *testing.T, pool *Pool, path string, workers int) []map[string]any {
	t.Helper()
	var mu sync.Mutex
	var all []map[string]any
	var wg sync.WaitGroup
	hold := make(chan struct{})
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			response, err := pool.Invoke(ctx, event(path))
			<-hold
			if err != nil {
				t.Errorf("Invoke: %v", err)
				return
			}
			var seen map[string]any
			if err := json.Unmarshal(response.Body, &seen); err != nil {
				t.Errorf("Not what a worker says of itself: %q", response.Body)
				return
			}
			mu.Lock()
			all = append(all, seen)
			mu.Unlock()
		}()
	}
	close(hold)
	wg.Wait()
	return all
}

func TestWorkersAreForkedFromAProcessThatLoadedTheFunction(t *testing.T) {
	pool, marker, err := startPreloaded(t, "preloaded:handler", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	// init_context ran once, for three workers
	if count := inits(t, marker); count != 1 {
		t.Errorf("init_context ran %d times", count)
	}
	if state := pool.State(); state.Ready != 3 || pool.Capacity() != 3 {
		t.Errorf("State %+v, capacity %d", state, pool.Capacity())
	}
	pids := pool.Pids()
	if len(pids) != 3 {
		t.Fatalf("Pids: %v", pids)
	}
	// each worker is a process of its own, with what was loaded elsewhere,
	// and its own number
	loaded, ids := map[any]bool{}, map[any]bool{}
	var holder int
	for attempt := 0; attempt < 20 && len(ids) < 3; attempt++ {
		for _, seen := range seenBy(t, pool, "/", 3) {
			pid := int(seen["pid"].(float64))
			holder = int(seen["loaded_in"].(float64))
			if pid == holder || seen["forked_in"] != seen["pid"] || seen["init_context"] != float64(1) || seen["after_fork"] != float64(1) ||
				int(seen["parent"].(float64)) != holder {
				t.Fatalf("A worker says: %v", seen)
			}
			loaded[seen["loaded_in"]], ids[seen["worker_id"]] = true, true
		}
	}
	if len(loaded) != 1 || len(ids) != 3 {
		t.Errorf("Loaded in %v, worker ids %v", loaded, ids)
	}

	// A worker that ends is forked again: the function is not loaded again.
	syscall.Kill(pids[0], syscall.SIGKILL) // nolint: errcheck
	eventually(t, "the worker is replaced", func() bool {
		after := pool.Pids()
		return len(after) == 3 && pool.State().Ready == 3 && !slicesContain(after, pids[0])
	})
	if count := inits(t, marker); count != 1 {
		t.Errorf("init_context ran %d times after a worker was replaced", count)
	}

	// The process they are forked from ends: its workers go with it, and
	// the pool starts over, loading the function again.
	before := pool.Pids()
	syscall.Kill(holder, syscall.SIGKILL) // nolint: errcheck
	eventually(t, "the function is loaded again", func() bool { return inits(t, marker) == 2 })
	eventually(t, "three new workers are ready", func() bool {
		after := pool.Pids()
		if len(after) != 3 || pool.State().Ready != 3 {
			return false
		}
		for _, pid := range before {
			if slicesContain(after, pid) {
				return false
			}
		}
		return true
	})
	if response := invoke(t, pool, event("/")); response.StatusCode != 200 {
		t.Errorf("A call after it: %d", response.StatusCode)
	}

	// at the end nothing is left: not the workers, not what they came from
	last := pool.Pids()
	var again map[string]any
	json.Unmarshal(invoke(t, pool, event("/")).Body, &again) // nolint: errcheck
	last = append(last, int(again["loaded_in"].(float64)))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool.Close(ctx) // nolint: errcheck
	eventually(t, "every process is gone", func() bool {
		for _, pid := range last {
			if !gone(pid) {
				return false
			}
		}
		return true
	})
}

// gone reports whether a process is no more: there is none with its number,
// or only what is left of one that exited until its parent asks how. Whether
// anybody asks is not the pool's to say when the test runs as the first
// process of a container, with nothing above it that collects what others
// leave: the gateway itself does collect them.
func gone(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return true
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false // no such file system: the process is there
	}
	// "pid (name) state ...", and the name may have brackets of its own
	end := strings.LastIndexByte(string(stat), ')')
	return end >= 0 && end+2 < len(stat) && stat[end+2] == 'Z'
}

func TestAForkedWorkerThatDiesAndLeavesAProcessBehind(t *testing.T) {
	// What the worker started has its connection open: the end of the
	// connection is not what tells of the end of the worker.
	pool, marker, err := startPreloaded(t, "preloaded:handler", 1, func(o *Options) { o.Workers = 1 })
	if err != nil {
		t.Fatal(err)
	}
	// in the middle of a call
	first := pool.Pids()[0]
	began := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := pool.Invoke(ctx, event("/leave-child")); !errors.Is(err, core.ErrUpstream) || time.Since(began) > 5*time.Second {
		t.Fatalf("A call to a worker that died: %v, after %s", err, time.Since(began))
	}
	replaced := func(before int) func() bool {
		return func() bool {
			pids := pool.Pids()
			return pool.State().Ready == 1 && len(pids) == 1 && pids[0] != before
		}
	}
	eventually(t, "the worker is replaced", replaced(first))

	// and with nothing to do
	var seen map[string]any
	json.Unmarshal(invoke(t, pool, event("/child")).Body, &seen) // nolint: errcheck
	second := int(seen["pid"].(float64))
	if gone(int(seen["child"].(float64))) {
		t.Fatalf("The worker left no process: %v", seen)
	}
	syscall.Kill(second, syscall.SIGKILL) // nolint: errcheck
	eventually(t, "the worker is replaced again", replaced(second))
	json.Unmarshal(invoke(t, pool, event("/")).Body, &seen) // nolint: errcheck
	if pid := int(seen["pid"].(float64)); pid == first || pid == second {
		t.Errorf("A call after it was answered by %v", seen)
	}
	if count := inits(t, marker); count != 1 {
		t.Errorf("init_context ran %d times", count)
	}
}

func TestHowAForkedWorkerEndedIsKnown(t *testing.T) {
	// the gateway is not the parent of the worker: it is told
	for path, want := range map[string]int{"/exit": 7, "/kill": 128 + int(syscall.SIGKILL)} {
		exited := make(chan int, 1)
		pool, _, err := startPreloaded(t, "preloaded:handler", 1, func(o *Options) {
			o.Workers, o.Restart = 1, false
			o.OnExit = func(_, exitCode int) { exited <- exitCode }
		})
		if err != nil {
			t.Fatal(err)
		}
		if path == "/kill" {
			syscall.Kill(pool.Pids()[0], syscall.SIGKILL) // nolint: errcheck
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			pool.Invoke(ctx, event(path)) // nolint: errcheck
			cancel()
		}
		select {
		case exitCode := <-exited:
			if exitCode != want {
				t.Errorf("%s: the worker is said to have ended with %d, not %d", path, exitCode, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: the end of the worker was not heard of", path)
		}
	}
}

func slicesContain(values []int, wanted int) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func TestForkedWorkersOfAnAsyncFunction(t *testing.T) {
	// what belongs to an event loop is made in after_fork, in each worker
	pool, _, err := startPreloaded(t, "preloaded_async:handler", 4, func(o *Options) { o.Workers = 2 })
	if err != nil {
		t.Fatal(err)
	}
	if pool.Capacity() != 8 {
		t.Errorf("Capacity %d of two workers that take four events each", pool.Capacity())
	}
	for range 6 {
		if body := string(invoke(t, pool, event("/")).Body); body != "made in after_fork|same loop: True|loaded elsewhere: True" {
			t.Errorf("A worker says %q", body)
		}
	}
}

func TestAFunctionThatCannotBeLoadedBeforeAFork(t *testing.T) {
	for name, c := range map[string]struct {
		handler string
		env     string
		want    string
	}{
		"init_context fails":       {"preloaded:handler", "PRELOAD_FAILS=1", "the model could not be loaded"},
		"init_context is async":    {"preloaded_async_init:handler", "X=1", "with preload, init_context runs before the workers are forked"},
		"after_fork fails":         {"preloaded:handler", "PRELOAD_AFTER_FORK_FAILS=1", "the worker could not be set up"},
		"the handler is not there": {"preloaded:missing", "X=1", "missing"},
	} {
		_, _, err := startPreloaded(t, c.handler, 1, func(o *Options) { o.Workers = 2; o.Restart = false }, c.env)
		var initErr *InitError
		if !errors.As(err, &initErr) || !strings.Contains(initErr.Message, c.want) {
			t.Errorf("%s: the start ended with %v", name, err)
		}
	}
}

func TestAFunctionThatCannotBeLoadedForManyWorkers(t *testing.T) {
	// The process that loads the function is gone before all the workers
	// are asked of it. What the start says is why the function could not be
	// loaded, and not that a worker found nobody to ask.
	for range 5 {
		_, _, err := startPreloaded(t, "preloaded:missing", 1, func(o *Options) { o.Workers = 48; o.Restart = false })
		var initErr *InitError
		if !errors.As(err, &initErr) || initErr.WorkerID != 0 || !strings.Contains(initErr.Message, "missing") {
			t.Errorf("The start ended with %v", err)
		}
	}
}

func TestAForkedWorkerHasTheStopGraceForWhatItRunsAtExit(t *testing.T) {
	// A worker with an event loop closes its connection, and then runs what
	// the function registered to run at exit. The end of the connection is
	// not when its time is up.
	for _, handler := range []string{"preloaded:handler", "preloaded:async_handler"} {
		marker := filepath.Join(t.TempDir(), "exits")
		pool, _, err := startPreloaded(t, handler, 1, func(o *Options) { o.Workers, o.StopGrace = 2, 6*time.Second },
			"PRELOAD_SLOW_EXIT=3", "PRELOAD_EXIT_MARKER="+marker)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		pool.Close(ctx) // nolint: errcheck
		cancel()
		data, _ := os.ReadFile(marker)
		if count := strings.Count(string(data), "an exit handler that takes 3.0 s finished"); count != 2 {
			t.Errorf("%s: %d of 2 workers finished what they run at exit:\n%s", handler, count, data)
		}
	}
}

// giveUpOn sends a call and leaves it after a moment.
func giveUpOn(t *testing.T, pool *Pool, ev *core.Event) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := pool.Invoke(ctx, ev); !errors.Is(err, core.ErrTimeout) {
		t.Fatalf("Expected a timeout, got %v", err)
	}
}

func TestAWorkerThatKeepsAnAbandonedCallIsReplaced(t *testing.T) {
	var restarts, abandoned atomic.Int32
	pool := startPool(t, "sample:handler", func(o *Options) {
		o.AbandonTimeout = 300 * time.Millisecond
		o.OnRestart = func() { restarts.Add(1) }
		o.OnAbandoned = func() { abandoned.Add(1) }
	})
	before := pool.Pids()
	// one that ends in time costs nothing
	giveUpOn(t, pool, sleepEvent(0.35))
	if response := invoke(t, pool, event("/")); response.StatusCode != 200 {
		t.Fatalf("Unexpected status %d", response.StatusCode)
	}
	time.Sleep(400 * time.Millisecond)
	if after := pool.Pids(); after[0] != before[0] || restarts.Load() != 0 || abandoned.Load() != 1 {
		t.Fatalf("The worker answered in time: had %v, have %v, %d restarts, %d abandoned", before, after, restarts.Load(), abandoned.Load())
	}
	giveUpOn(t, pool, sleepEvent(60))
	begin := time.Now()
	if response := invoke(t, pool, event("/")); response.StatusCode != 200 {
		t.Errorf("Unexpected status %d", response.StatusCode)
	}
	if waited := time.Since(begin); waited > 20*time.Second {
		t.Errorf("The next call waited %s", waited)
	}
	if after := pool.Pids(); len(after) != 1 || after[0] == before[0] || restarts.Load() != 1 || abandoned.Load() != 2 {
		t.Errorf("Had %v, have %v, %d restarts, %d abandoned", before, after, restarts.Load(), abandoned.Load())
	}
}

func TestAWorkerIsReplacedOnceTheOtherCallsAreAnswered(t *testing.T) {
	var restarts atomic.Int32
	pool := startPool(t, "sample:handler", func(o *Options) {
		o.MaxFrameSize = -2 // two at a time
		o.AbandonTimeout = 800 * time.Millisecond
		o.OnRestart = func() { restarts.Add(1) }
	})
	answered := make(chan error, 1)
	go func() {
		response, err := pool.Invoke(context.Background(), sleepEvent(2.2))
		if err == nil && response.StatusCode != 200 {
			err = fmt.Errorf("status %d", response.StatusCode)
		}
		answered <- err
	}()
	time.Sleep(100 * time.Millisecond)
	giveUpOn(t, pool, sleepEvent(60))
	eventually(t, "the worker is to be replaced", func() bool { return pool.State().Ready == 0 })
	if err := pool.Ready(context.Background()); err == nil || !strings.Contains(err.Error(), "being replaced") {
		t.Errorf("A pool that takes no call says of its readiness: %v", err)
	}
	// the worker is to be replaced: it is given nothing new, and what it
	// still does is not cut
	ctx := core.WithQueueDeadline(context.Background(), time.Now())
	if _, err := pool.Invoke(ctx, event("/")); !errors.Is(err, core.ErrBusy) {
		t.Errorf("Expected busy while the worker is replaced, got %v", err)
	}
	if restarts.Load() != 0 {
		t.Error("The worker was replaced while a call was waited for")
	}
	if err := <-answered; err != nil {
		t.Errorf("The other call was cut: %v", err)
	}
	if response := invoke(t, pool, event("/")); response.StatusCode != 200 || restarts.Load() != 1 {
		t.Errorf("After the replacement: %d, %d restarts", response.StatusCode, restarts.Load())
	}
}

func TestTheSocketOfThePreloaderIsPrivate(t *testing.T) {
	pool := startPool(t, "sample:handler", func(o *Options) {
		o.Preload = PythonPreloadCommand(o.Env, "sample:handler", 1)
	})
	info, err := os.Stat(pool.preloadedAt)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("The socket has mode %o", mode)
	}
}

func TestALongCallDoesNotKeepAWorkerOutOfUse(t *testing.T) {
	var restarts atomic.Int32
	pool := startPool(t, "sample:handler", func(o *Options) {
		o.MaxFrameSize = -4 // four at a time
		o.AbandonTimeout = 300 * time.Millisecond
		o.OnRestart = func() { restarts.Add(1) }
	})
	answered := make(chan error, 1)
	go func() {
		_, err := pool.Invoke(context.Background(), sleepEvent(5))
		answered <- err
	}()
	time.Sleep(100 * time.Millisecond)
	giveUpOn(t, pool, sleepEvent(60))
	eventually(t, "the worker is to be replaced", func() bool { return pool.State().Ready == 0 })
	begin := time.Now()
	if response := invoke(t, pool, event("/")); response.StatusCode != 200 {
		t.Errorf("Unexpected status %d", response.StatusCode)
	}
	if waited := time.Since(begin); waited > 2*time.Second {
		t.Errorf("The next call waited %s for a call that is not its own", waited)
	}
	if state := pool.State(); state.Ready != 1 || restarts.Load() != 0 {
		t.Errorf("The worker takes calls again: %+v, %d restarts", state, restarts.Load())
	}
	// the long call is not cut, and at its end the worker is replaced
	if err := <-answered; err != nil {
		t.Errorf("The long call was cut: %v", err)
	}
	eventually(t, "the worker is replaced", func() bool { return restarts.Load() == 1 && pool.State().Ready == 1 })
}

func TestAWorkerIsKeptOutOfUseOnceForALongCall(t *testing.T) {
	var restarts atomic.Int32
	pool := startPool(t, "sample:handler", func(o *Options) {
		o.MaxFrameSize = -5 // five at a time
		o.AbandonTimeout = 300 * time.Millisecond
		o.OnRestart = func() { restarts.Add(1) }
	})
	answered := make(chan error, 1)
	go func() {
		_, err := pool.Invoke(context.Background(), sleepEvent(5))
		answered <- err
	}()
	time.Sleep(100 * time.Millisecond)
	giveUpOn(t, pool, sleepEvent(1.2)) // answered late: its place is free again
	eventually(t, "the worker is to be replaced", func() bool { return pool.State().Ready == 0 })
	eventually(t, "the worker takes calls again", func() bool { return pool.State().Ready == 1 })
	time.Sleep(700 * time.Millisecond) // the late answer has come
	for range 2 {
		giveUpOn(t, pool, sleepEvent(60))
		for until := time.Now().Add(700 * time.Millisecond); time.Now().Before(until); time.Sleep(5 * time.Millisecond) {
			if state := pool.State(); state.Ready != 1 {
				t.Fatalf("The worker is out of use again: %+v", state)
			}
		}
	}
	// the calls that were given up still have it replaced
	if err := <-answered; err != nil {
		t.Errorf("The long call was cut: %v", err)
	}
	eventually(t, "the worker is replaced", func() bool { return restarts.Load() == 1 && pool.State().Ready == 1 })
}

// Calls that overlap leave no moment without one that is waited for. A worker
// that was held back before is replaced for a later call all the same, once the
// long calls of that time are over.
func TestAWorkerUnderSteadyTrafficIsReplacedForALaterCall(t *testing.T) {
	for name, c := range map[string]struct{ long, late float64 }{
		"the late call is answered while the worker is held back": {long: 1.5, late: 0.9},
		"a long call outlasts the wait":                           {long: 2, late: 1.6},
	} {
		t.Run(name, func(t *testing.T) {
			var restarts atomic.Int32
			pool := startPool(t, "sample:handler", func(o *Options) {
				o.MaxFrameSize = -6 // six at a time
				o.AbandonTimeout = 500 * time.Millisecond
				o.OnRestart = func() { restarts.Add(1) }
			})
			answered := make(chan error, 1)
			go func() {
				_, err := pool.Invoke(context.Background(), sleepEvent(c.long))
				answered <- err
			}()
			time.Sleep(100 * time.Millisecond)
			giveUpOn(t, pool, sleepEvent(c.late))
			eventually(t, "the worker is held back", func() bool { return pool.State().Ready == 0 })
			eventually(t, "the worker takes calls again", func() bool { return pool.State().Ready == 1 })

			var clients sync.WaitGroup
			stop := make(chan struct{})
			defer func() { close(stop); clients.Wait() }()
			for index := range 3 {
				clients.Add(1)
				go func() {
					defer clients.Done()
					time.Sleep(time.Duration(index) * 100 * time.Millisecond)
					for {
						select {
						case <-stop:
							return
						default:
						}
						if _, err := pool.Invoke(context.Background(), sleepEvent(0.3)); err != nil {
							t.Errorf("A call of the traffic was cut: %v", err)
							return
						}
					}
				}()
			}
			if err := <-answered; err != nil {
				t.Errorf("The long call was cut: %v", err)
			}
			time.Sleep(500 * time.Millisecond) // the late call is answered too
			if restarts.Load() != 0 {
				t.Fatal("The worker was replaced with no call left to replace it for")
			}
			giveUpOn(t, pool, sleepEvent(60))
			for until := time.Now().Add(6 * time.Second); restarts.Load() == 0; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(until) {
					t.Fatal("The worker is not replaced for the call that is stuck")
				}
			}
		})
	}
}

func TestAWorkerThatAnswersAfterAllIsKept(t *testing.T) {
	var restarts atomic.Int32
	pool := startPool(t, "sample:handler", func(o *Options) {
		o.MaxFrameSize = -2 // two at a time
		o.AbandonTimeout = 500 * time.Millisecond
		o.OnRestart = func() { restarts.Add(1) }
	})
	before := pool.Pids()
	answered := make(chan error, 1)
	go func() {
		_, err := pool.Invoke(context.Background(), sleepEvent(2.5))
		answered <- err
	}()
	time.Sleep(100 * time.Millisecond)
	giveUpOn(t, pool, sleepEvent(1)) // late by the time it is answered
	eventually(t, "the worker is to be replaced", func() bool { return pool.State().Ready == 0 })
	eventually(t, "the worker takes calls again", func() bool { return pool.State().Ready == 1 })
	if err := <-answered; err != nil {
		t.Errorf("The other call was cut: %v", err)
	}
	invoke(t, pool, event("/"))
	if after := pool.Pids(); restarts.Load() != 0 || len(after) != 1 || after[0] != before[0] {
		t.Errorf("Had %v, have %v, %d restarts", before, after, restarts.Load())
	}
}

func TestWhatAForkedWorkerStartedGoesWithIt(t *testing.T) {
	children := filepath.Join(t.TempDir(), "children")
	child := func() int {
		data, _ := os.ReadFile(children)
		pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
		return pid
	}
	begin := func(change func(*Options)) *Pool {
		os.Remove(children) // nolint: errcheck
		pool, _, err := startPreloaded(t, "preloaded:handler", 1, func(o *Options) {
			o.Workers = 1
			if change != nil {
				change(o)
			}
		}, "PRELOAD_CHILDREN="+children)
		if err != nil {
			t.Fatal(err)
		}
		return pool
	}
	// blocked on a process, and replaced for it
	pool := begin(func(o *Options) { o.AbandonTimeout = 300 * time.Millisecond })
	before := pool.Pids()[0]
	giveUpOn(t, pool, event("/wait-for-child"))
	eventually(t, "the process is started", func() bool { return child() != 0 })
	eventually(t, "the worker is replaced", func() bool {
		pids := pool.Pids()
		return len(pids) == 1 && pids[0] != before && pool.State().Ready == 1
	})
	eventually(t, "the process went with the worker", func() bool { return gone(child()) })

	// the process that holds the function dies: its workers are in groups
	// of their own, and still go with it
	pool = begin(nil)
	var seen map[string]any
	json.Unmarshal(invoke(t, pool, event("/")).Body, &seen) // nolint: errcheck
	giveUpOn(t, pool, event("/wait-for-child"))
	eventually(t, "the process is started", func() bool { return child() != 0 })
	syscall.Kill(int(seen["loaded_in"].(float64)), syscall.SIGKILL) // nolint: errcheck
	eventually(t, "the worker and its process are gone", func() bool {
		return gone(int(seen["pid"].(float64))) && gone(child())
	})

	// and at the end
	pool = begin(nil)
	worker := pool.Pids()[0]
	giveUpOn(t, pool, event("/wait-for-child"))
	eventually(t, "the process is started", func() bool { return child() != 0 })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool.Close(ctx) // nolint: errcheck
	eventually(t, "nothing is left", func() bool { return gone(worker) && gone(child()) })
}
