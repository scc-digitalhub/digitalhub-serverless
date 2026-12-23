// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package worker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"syscall"
	"time"

	"go.opentelemetry.io/otel/propagation"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/supervisor"
)

// Options configure a pool of managed workers.
type Options struct {
	// Command returns the command line of the worker with the given index.
	// The worker finds its connection on file descriptor 3.
	Command func(workerID int) []string
	// Env is the environment of the workers, Dir their working directory.
	Env []string
	Dir string
	// Workers is the number of processes.
	Workers int
	// InitTimeout bounds the time a worker has to become ready; zero means no
	// limit.
	InitTimeout time.Duration
	// Restart restarts a worker that exits, with a backoff. Without it the
	// exit of a worker is reported to OnExit.
	Restart bool
	// MaxFrameSize bounds a frame; zero means DefaultMaxFrameSize.
	MaxFrameSize int
	// StopGrace is the time a worker has to exit when the pool closes.
	StopGrace time.Duration
	Logger    *slog.Logger
	// OnState is called, without the pool's lock, whenever the readiness of
	// the pool may have changed.
	OnState func(State)
	// OnStarted is called once, when the process of every worker is running,
	// before any of them is ready.
	OnStarted func()
	// OnExit is called when a worker exits and is not restarted.
	OnExit func(workerID, exitCode int)
	// OnRestartsExhausted is called when a worker failed to come back
	// maxFailedRestarts times in a row.
	OnRestartsExhausted func(workerID int)
}

// maxFailedRestarts is the number of consecutive failed restarts after which
// the gateway reports itself as not live.
const maxFailedRestarts = 5

// State summarises the readiness of the pool.
type State struct {
	Ready, Total int
	// Detail says what the workers that are not ready are doing.
	Detail string
}

// InitError is the failure of a worker to initialise: a fatal frame, or its
// exit before it was ready.
type InitError struct {
	WorkerID  int
	Message   string
	Traceback string
}

func (e *InitError) Error() string {
	return fmt.Sprintf("worker %d failed to initialise: %s", e.WorkerID, e.Message)
}

// Pool is a core.Workload made of worker processes.
type Pool struct {
	opts Options

	mu      sync.Mutex
	procs   []*proc
	changed chan struct{} // closed and replaced whenever capacity may have changed
	closed  bool
}

type procState int

const (
	procStarting procState = iota
	procReady
	procDead
)

// link is the connection to one incarnation of a worker. A call keeps the
// link it was sent on, so that nothing of it can reach the process that
// replaces the worker after a restart.
type link struct {
	conn    net.Conn
	writeMu sync.Mutex
}

func (l *link) send(header any, body []byte) error {
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	return writeFrame(l.conn, header, body)
}

// proc is one worker: a process and its link, replaced when it restarts.
type proc struct {
	id int

	// the fields below are guarded by Pool.mu
	process     *supervisor.Process
	link        *link
	state       procState
	stage       string
	concurrency int
	inflight    int
	pending     map[string]*call
	initErr     *InitError
	initDone    chan struct{} // closed when the worker is ready or failed to become so
	backoff     supervisor.Backoff
}

// call is an event waiting for its answer.
type call struct {
	link   *link           // where the event was sent
	first  chan callResult // the response, or the head of a stream
	stream chan []byte     // the chunks of a streamed response
	gone   chan struct{}   // closed when the caller stopped waiting
	// guarded by Pool.mu
	abandoned bool
	streaming bool
	streamErr error
}

type callResult struct {
	response *core.Response
	err      error
}

// NewPool returns a pool; Start starts its workers.
func NewPool(opts Options) *Pool {
	if opts.Workers < 1 {
		opts.Workers = 1
	}
	if opts.MaxFrameSize == 0 {
		opts.MaxFrameSize = DefaultMaxFrameSize
	}
	if opts.StopGrace == 0 {
		opts.StopGrace = 5 * time.Second
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	return &Pool{opts: opts, changed: make(chan struct{})}
}

// Start starts every worker and waits until all of them are ready. It
// returns an *InitError when one fails to initialise.
func (p *Pool) Start(ctx context.Context) error {
	p.mu.Lock()
	for id := range p.opts.Workers {
		p.procs = append(p.procs, &proc{id: id})
	}
	procs := append([]*proc(nil), p.procs...)
	p.mu.Unlock()

	for _, worker := range procs {
		if err := p.launch(worker); err != nil {
			return fmt.Errorf("starting worker %d: %w", worker.id, err)
		}
	}
	if p.opts.OnStarted != nil {
		p.opts.OnStarted()
	}
	var deadline <-chan time.Time
	if p.opts.InitTimeout > 0 {
		timer := time.NewTimer(p.opts.InitTimeout)
		defer timer.Stop()
		deadline = timer.C
	}
	for _, worker := range procs {
		p.mu.Lock()
		initDone := worker.initDone
		p.mu.Unlock()
		select {
		case <-initDone:
			p.mu.Lock()
			err := worker.initErr
			p.mu.Unlock()
			if err != nil {
				return err
			}
		case <-deadline:
			return &InitError{WorkerID: worker.id, Message: fmt.Sprintf("not ready after %s", p.opts.InitTimeout)}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// launch starts the process of a worker and the goroutines that serve it.
func (p *Pool) launch(worker *proc) error {
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return fmt.Errorf("socketpair: %w", err)
	}
	ours, theirs := os.NewFile(uintptr(pair[0]), "worker-gateway"), os.NewFile(uintptr(pair[1]), "worker")
	syscall.CloseOnExec(pair[0])
	conn, err := net.FileConn(ours)
	ours.Close()
	if err != nil {
		theirs.Close()
		return err
	}
	process, err := supervisor.Start(supervisor.Spec{
		Argv: p.opts.Command(worker.id), Env: p.opts.Env, Dir: p.opts.Dir, ExtraFiles: []*os.File{theirs},
	})
	theirs.Close()
	if err != nil {
		conn.Close()
		return err
	}

	// hello is the first frame on the link: it goes out before the link can
	// be seen by anything else
	connection := &link{conn: conn}
	workerID := worker.id
	hello := outFrame{T: frameHello, V: ProtocolVersion, WorkerID: &workerID, MaxFrame: p.opts.MaxFrameSize}
	if err := connection.send(hello, nil); err != nil {
		process.Stop(time.Second)
		conn.Close()
		return err
	}

	p.mu.Lock()
	if p.closed {
		// the pool was closed while the process was starting
		p.mu.Unlock()
		process.Stop(time.Second)
		conn.Close()
		return errClosed
	}
	worker.process, worker.link = process, connection
	worker.state, worker.stage = procStarting, "starting"
	worker.concurrency, worker.inflight = 1, 0
	worker.pending = map[string]*call{}
	worker.initErr = nil
	worker.initDone = make(chan struct{})
	initDone := worker.initDone
	p.mu.Unlock()

	p.opts.Logger.Debug("worker started", "worker_id", worker.id, "pid", process.Pid())
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		p.read(worker, conn, process, initDone)
	}()
	go p.watch(worker, conn, process, initDone, readDone)
	p.notify()
	return nil
}

// errClosed is returned by launch when the pool is closed.
var errClosed = errors.New("the pool is closed")

// lastFramesGrace bounds the wait for the reader of a worker that exited to
// reach the end of its connection.
const lastFramesGrace = 500 * time.Millisecond

// read handles the frames of one incarnation of a worker until its
// connection ends.
func (p *Pool) read(worker *proc, conn net.Conn, process *supervisor.Process, initDone chan struct{}) {
	// small frames come several to a read
	reader := bufio.NewReaderSize(conn, 64*1024)
	for {
		raw, body, err := readFrame(reader, p.opts.MaxFrameSize)
		if err != nil {
			if errors.Is(err, ErrFrame) {
				p.opts.Logger.Error("worker sent an invalid frame", "worker_id", worker.id, "error", err.Error())
				process.Signal(syscall.SIGKILL)
			}
			return // the exit of the process is handled by watch
		}
		frame, err := decodeHeader(raw)
		if err != nil {
			p.opts.Logger.Error("worker sent an invalid frame", "worker_id", worker.id, "error", err.Error())
			process.Signal(syscall.SIGKILL)
			return
		}
		switch frame.T {
		case frameStatus:
			p.mu.Lock()
			worker.stage = frame.Stage
			p.mu.Unlock()
			p.notify()
		case frameReady:
			if frame.V != ProtocolVersion {
				p.failInit(worker, initDone, &InitError{WorkerID: worker.id,
					Message: fmt.Sprintf("worker speaks protocol version %d, the gateway version %d", frame.V, ProtocolVersion)})
				process.Signal(syscall.SIGKILL)
				return
			}
			p.mu.Lock()
			worker.state, worker.stage = procReady, "ready"
			worker.concurrency = max(frame.Concurrency, 1)
			worker.backoff.Reset()
			p.signalChanged()
			p.mu.Unlock()
			closeOnce(initDone)
			p.opts.Logger.Debug("worker ready", "worker_id", worker.id, "pid", frame.PID, "concurrency", frame.Concurrency)
			p.notify()
		case frameFatal:
			p.failInit(worker, initDone, &InitError{WorkerID: worker.id, Message: frame.Message, Traceback: frame.Traceback})
		case frameResponse, frameChunk, frameEnd, frameError:
			p.answer(worker, frame, body)
		}
		// unknown frame types are ignored
	}
}

func closeOnce(ch chan struct{}) {
	select {
	case <-ch:
	default:
		close(ch)
	}
}

func (p *Pool) failInit(worker *proc, initDone chan struct{}, initErr *InitError) {
	p.mu.Lock()
	select {
	case <-initDone:
	default:
		worker.initErr = initErr
		close(initDone)
	}
	p.mu.Unlock()
}

// answer routes a frame to the call it answers.
func (p *Pool) answer(worker *proc, frame *inFrame, body []byte) {
	p.mu.Lock()
	pending, found := worker.pending[frame.ID]
	if !found {
		p.mu.Unlock()
		return // unknown or already answered: discard
	}
	terminal := frame.T != frameChunk
	if terminal {
		delete(worker.pending, frame.ID)
		worker.inflight--
		p.signalChanged()
	}
	abandoned, streaming := pending.abandoned, pending.streaming
	if frame.T == frameChunk {
		pending.streaming = true
	}
	if frame.T == frameError && streaming {
		pending.streamErr = fmt.Errorf("%w: the handler failed in the middle of a stream: %s", core.ErrUpstream, frame.Message)
	}
	p.mu.Unlock()
	if abandoned {
		// nobody is waiting and the slot was released above; a reader that is
		// still on the stream is told that it is over
		if terminal && streaming {
			close(pending.stream)
		}
		return
	}

	switch frame.T {
	case frameResponse:
		pending.first <- callResult{response: &core.Response{
			StatusCode: statusOr(frame.Status), ContentType: contentTypeOr(frame.ContentType), Headers: frame.Headers, Body: body,
		}}
	case frameError:
		if streaming {
			close(pending.stream)
			return
		}
		pending.first <- callResult{response: &core.Response{
			StatusCode:  http.StatusInternalServerError,
			ContentType: "text/plain",
			Body:        fmt.Appendf(nil, "Exception caught in handler - %q: %s", frame.Message, frame.Traceback),
		}}
	case frameChunk:
		if !streaming {
			pending.first <- callResult{response: &core.Response{
				StatusCode: statusOr(frame.Status), ContentType: contentTypeOr(frame.ContentType), Headers: frame.Headers,
				Stream: pending.stream,
				StreamErr: func() error {
					p.mu.Lock()
					defer p.mu.Unlock()
					return pending.streamErr
				},
			}}
		}
		if len(body) > 0 {
			select {
			case pending.stream <- body:
			case <-pending.gone:
			}
		}
	case frameEnd:
		if streaming {
			close(pending.stream)
		} else {
			// an end without a chunk: an empty answer, as a worker sends for a cancelled event
			pending.first <- callResult{response: &core.Response{StatusCode: http.StatusOK, ContentType: "text/plain"}}
		}
	}
}

func statusOr(status int) int {
	if status == 0 {
		return http.StatusOK
	}
	return status
}

func contentTypeOr(contentType string) string {
	if contentType == "" {
		return "text/plain"
	}
	return contentType
}

// watch waits for the process of a worker to exit, fails what it was doing
// and restarts it.
func (p *Pool) watch(worker *proc, conn net.Conn, process *supervisor.Process, initDone, readDone chan struct{}) {
	<-process.Done()
	// The last frames of the worker may still be in the socket, above all the
	// fatal one that says why it exits: the reader takes them before the
	// connection is closed. A process the worker left behind may hold the
	// other end open, so the wait is bounded.
	select {
	case <-readDone:
	case <-time.After(lastFramesGrace):
	}
	conn.Close()
	exitCode, _ := process.ExitCode()

	p.mu.Lock()
	wasReady := worker.state == procReady
	worker.state, worker.stage = procDead, "exited"
	failed := worker.pending
	worker.pending = map[string]*call{}
	worker.inflight = 0
	closed := p.closed
	select {
	case <-initDone:
	default:
		worker.initErr = &InitError{WorkerID: worker.id, Message: fmt.Sprintf("exited with status %d before it was ready", exitCode)}
		close(initDone)
	}
	delay := worker.backoff.Next()
	failures := worker.backoff.Failures()
	p.signalChanged()
	p.mu.Unlock()

	for _, pending := range failed {
		p.failCall(pending)
	}
	p.notify()
	if closed {
		return
	}
	p.opts.Logger.Error("worker exited", "worker_id", worker.id, "exit_code", exitCode, "was_ready", wasReady)
	if !p.opts.Restart {
		if p.opts.OnExit != nil {
			p.opts.OnExit(worker.id, exitCode)
		}
		return
	}
	if failures > maxFailedRestarts && p.opts.OnRestartsExhausted != nil {
		p.opts.OnRestartsExhausted(worker.id)
	}
	if wasReady && failures == 1 {
		delay = 0 // a worker that was serving comes back at once the first time
	}
	for {
		time.Sleep(delay)
		// launch checks, under the lock, that the pool was not closed meanwhile
		err := p.launch(worker)
		if err == nil || errors.Is(err, errClosed) {
			return
		}
		// the process could not even be started: try again, more and more slowly
		p.opts.Logger.Error("worker could not be restarted", "worker_id", worker.id, "error", err.Error())
		p.mu.Lock()
		delay = worker.backoff.Next()
		failures = worker.backoff.Failures()
		p.mu.Unlock()
		if failures > maxFailedRestarts && p.opts.OnRestartsExhausted != nil {
			p.opts.OnRestartsExhausted(worker.id)
		}
	}
}

// failCall ends a call whose worker died.
func (p *Pool) failCall(pending *call) {
	p.mu.Lock()
	abandoned, streaming := pending.abandoned, pending.streaming
	if streaming {
		pending.streamErr = fmt.Errorf("%w: the worker exited in the middle of a stream", core.ErrUpstream)
	}
	p.mu.Unlock()
	switch {
	case streaming:
		close(pending.stream)
	case abandoned:
	default:
		pending.first <- callResult{err: fmt.Errorf("%w: the worker exited", core.ErrUpstream)}
	}
}

// signalChanged wakes the calls waiting for capacity. The caller holds mu.
func (p *Pool) signalChanged() {
	close(p.changed)
	p.changed = make(chan struct{})
}

func (p *Pool) notify() {
	if p.opts.OnState != nil {
		p.opts.OnState(p.State())
	}
}

// State returns the readiness of the pool.
func (p *Pool) State() State {
	p.mu.Lock()
	defer p.mu.Unlock()
	state := State{Total: len(p.procs)}
	stages := map[string]int{}
	var order []string
	for _, worker := range p.procs {
		if worker.state == procReady {
			state.Ready++
			continue
		}
		if stages[worker.stage] == 0 {
			order = append(order, worker.stage)
		}
		stages[worker.stage]++
	}
	for index, stage := range order {
		if index > 0 {
			state.Detail += ", "
		}
		state.Detail += fmt.Sprintf("%s in %d of %d workers", stage, stages[stage], state.Total)
	}
	return state
}

// Capacity is the number of events the pool handles at the same time when
// all its workers are ready.
func (p *Pool) Capacity() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	capacity := 0
	for _, worker := range p.procs {
		capacity += max(worker.concurrency, 1)
	}
	return capacity
}

// Pids returns the process ids of the running workers.
func (p *Pool) Pids() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	var pids []int
	for _, worker := range p.procs {
		if worker.state != procDead && worker.process != nil {
			pids = append(pids, worker.process.Pid())
		}
	}
	return pids
}

// acquire waits for a ready worker with a free slot, takes the slot and
// returns the worker with its current link. The wait ends at the queue
// deadline of the context, if it has one: with ErrBusy when the workers are
// busy, with ErrUpstream when none of them is ready at all.
func (p *Pool) acquire(ctx context.Context) (*proc, *link, error) {
	var expired <-chan time.Time
	if deadline, bounded := core.QueueDeadline(ctx); bounded {
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		expired = timer.C
	}
	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, nil, core.ErrShutdown
		}
		var best *proc
		ready := 0
		for _, worker := range p.procs {
			if worker.state != procReady {
				continue
			}
			ready++
			if worker.inflight < worker.concurrency && (best == nil || worker.inflight < best.inflight) {
				best = worker
			}
		}
		if best != nil {
			best.inflight++
			connection := best.link
			p.mu.Unlock()
			return best, connection, nil
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-changed:
		case <-expired:
			if ready == 0 {
				return nil, nil, fmt.Errorf("%w: no worker is ready", core.ErrUpstream)
			}
			return nil, nil, core.ErrBusy
		case <-ctx.Done():
			return nil, nil, contextError(ctx)
		}
	}
}

// maxBody is the largest body that fits a frame, whatever its header.
func (p *Pool) maxBody() int {
	return p.opts.MaxFrameSize - MaxHeaderSize
}

func contextError(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return core.ErrTimeout
	}
	return ctx.Err()
}

var traceContext = propagation.TraceContext{}

// Invoke sends the event to a worker and waits for its answer.
func (p *Pool) Invoke(ctx context.Context, ev *core.Event) (*core.Response, error) {
	if len(ev.Body) > p.maxBody() {
		// the worker would have to close the connection on such a frame
		return nil, fmt.Errorf("%w: a body of %d bytes does not fit a frame of %d", core.ErrTooLarge, len(ev.Body), p.opts.MaxFrameSize)
	}
	worker, connection, err := p.acquire(ctx)
	if err != nil {
		return nil, err
	}
	pending := &call{link: connection, first: make(chan callResult, 1), stream: make(chan []byte, 16), gone: make(chan struct{})}
	p.mu.Lock()
	if worker.link != connection || worker.state != procReady {
		// the worker died between acquire and now, and its slots with it
		p.mu.Unlock()
		return nil, fmt.Errorf("%w: the worker exited", core.ErrUpstream)
	}
	if _, duplicate := worker.pending[ev.ID]; duplicate {
		worker.inflight--
		p.signalChanged()
		p.mu.Unlock()
		return nil, fmt.Errorf("event id %q is already in flight", ev.ID)
	}
	worker.pending[ev.ID] = pending
	p.mu.Unlock()

	carrier := propagation.MapCarrier{}
	traceContext.Inject(ctx, carrier)
	header := eventFrame{
		T: frameEvent, ID: ev.ID, Kind: ev.Interface, Name: ev.Name, Method: ev.Method, Path: ev.Path, URL: ev.URL,
		Headers: ev.Headers, Fields: ev.Fields, ContentType: ev.ContentType, TS: ev.Timestamp.UnixMilli(),
		Traceparent: carrier.Get("traceparent"), HasBody: ev.Body != nil,
	}
	if header.Headers == nil {
		header.Headers = map[string]string{}
	}
	if header.Fields == nil {
		header.Fields = map[string]any{}
	}
	if err := connection.send(header, ev.Body); err != nil {
		p.mu.Lock()
		if current, still := worker.pending[ev.ID]; still && current == pending {
			delete(worker.pending, ev.ID)
			worker.inflight--
			p.signalChanged()
		}
		p.mu.Unlock()
		if errors.Is(err, ErrFrame) {
			// the header alone is over the limit: nothing was written
			return nil, fmt.Errorf("%w: %v", core.ErrTooLarge, err)
		}
		return nil, fmt.Errorf("%w: %v", core.ErrUpstream, err)
	}

	select {
	case result := <-pending.first:
		if result.err == nil && result.response.Stream != nil {
			// keep watching the caller while the stream lasts
			go func() {
				<-ctx.Done()
				p.abandon(worker, ev.ID, pending)
			}()
		}
		return result.response, result.err
	case <-ctx.Done():
		p.abandon(worker, ev.ID, pending)
		return nil, contextError(ctx)
	}
}

// abandon tells the worker that nobody waits for the event any more. Whoever
// reads the stream of the call must stop on its own when its context ends:
// the stream is closed only when the worker sends the last frame. The slot
// stays taken until the worker sends the last frame for it, because a
// handler that cannot be interrupted is still running.
func (p *Pool) abandon(worker *proc, id string, pending *call) {
	p.mu.Lock()
	current, inFlight := worker.pending[id]
	if !inFlight || current != pending || pending.abandoned {
		p.mu.Unlock()
		return
	}
	pending.abandoned = true
	if pending.streaming {
		pending.streamErr = fmt.Errorf("the caller stopped reading the stream: %w", context.Canceled)
	}
	p.mu.Unlock()
	close(pending.gone)
	pending.link.send(outFrame{T: frameCancel, ID: id}, nil) // nolint: errcheck
}

// Ready returns nil when at least one worker can take events.
func (p *Pool) Ready(context.Context) error {
	if state := p.State(); state.Ready == 0 {
		return fmt.Errorf("no worker is ready: %s", state.Detail)
	}
	return nil
}

// Close stops the workers: it lets them finish until ctx is done, then
// terminates them.
func (p *Pool) Close(ctx context.Context) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	procs := append([]*proc(nil), p.procs...)
	p.signalChanged()
	p.mu.Unlock()

	grace := p.opts.StopGrace.Milliseconds()
	var wg sync.WaitGroup
	for _, worker := range procs {
		p.mu.Lock()
		process, connection := worker.process, worker.link
		alive := worker.state != procDead && process != nil
		p.mu.Unlock()
		if !alive {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			connection.send(outFrame{T: frameDrain}, nil)                    // nolint: errcheck
			connection.send(outFrame{T: frameStop, DeadlineMs: &grace}, nil) // nolint: errcheck
			select {
			case <-process.Done():
			case <-ctx.Done():
				process.Stop(time.Second)
			case <-time.After(p.opts.StopGrace):
				process.Stop(time.Second)
			}
		}()
	}
	wg.Wait()
	return nil
}
