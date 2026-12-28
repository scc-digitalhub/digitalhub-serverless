// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.opentelemetry.io/otel/propagation"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/supervisor"
)

// Options configure a pool of workers: processes the gateway starts, or one
// worker that someone else runs and the gateway connects to.
type Options struct {
	// Command returns the command line of the worker with the given index.
	// The worker finds its connection on file descriptor 3.
	Command func(workerID int) []string
	// Preload, when set, makes the workers copies of one process that has
	// loaded the function: the pool starts that process with the command
	// Preload returns for the Unix socket it is to listen on, and connects
	// to it once for each worker. The process forks a worker for each
	// connection, after it has loaded the function, once. What the function
	// holds in memory when it is loaded, a model as a rule, is then shared
	// by the workers and not copied for each. Command does not apply; Env,
	// Dir, Workers and Restart do.
	//
	// The process has a pipe as file descriptor 3, on which it says, in
	// frames without a body, which worker it forked for which connection and
	// how each ended: "forked" and "exited", with the "link" that the hello
	// of the connection carried, the "pid", and the "status" or the "signal"
	// the worker ended with. The connection alone does not say that a worker
	// is gone: a process the worker started holds it open.
	Preload func(socket string) []string
	// Address is where an external worker listens: unix:///path or
	// tcp://host:port. With it the pool starts no process: it connects, on
	// one connection, and connects again when that one is lost. Command,
	// Env, Dir, Workers and Restart do not apply.
	Address string
	// RetryPeriod is the wait between two attempts to connect to an external
	// worker. Default one second.
	RetryPeriod time.Duration
	// StallTimeout is how long a write to a worker may make no progress
	// before the worker is given up. Zero means DefaultStallTimeout, and
	// NoStallTimeout that a worker is never given up for it.
	StallTimeout time.Duration
	// AbandonTimeout is how long a worker may go on with a call that nobody
	// waits for any more. After it the worker is to be replaced: its process
	// is ended and started again as soon as none of its calls is waited for.
	// To get there it is given no new call, for this same time at most; when
	// other calls last longer than that it takes calls again, in the places
	// it has left, and is replaced at the first moment nobody waits for any
	// of them. Zero means never: the call keeps its place until the worker
	// answers it. It needs Restart, and does not apply to an external worker.
	AbandonTimeout time.Duration
	// StreamBacklog is how many bytes of a streamed answer may wait to be
	// read by its caller, on a worker that takes several events at a time:
	// a stream that passes it is ended with ErrSlowReader. Default
	// DefaultStreamBacklog. A worker that takes one event at a time has no
	// such bound: its stream is paced by its reader.
	StreamBacklog int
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
	// or an external worker is connected to for the first time, before any
	// of them is ready.
	OnStarted func()
	// OnExit is called when a worker exits and is not restarted.
	OnExit func(workerID, exitCode int)
	// OnRestart is called each time the process of a worker is started
	// again.
	OnRestart func()
	// OnAbandoned is called for each call that is given up while a worker
	// still handles it.
	OnAbandoned func()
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
	// Connected is the number of workers there is a link to: a process that
	// runs, or a connection to an external worker.
	Connected int
	// Detail says what the workers that are not ready are doing.
	Detail string
}

// NotReadyError is an external worker that was not ready in the time it had.
type NotReadyError struct {
	After  time.Duration
	Detail string
}

func (e *NotReadyError) Error() string {
	return fmt.Sprintf("the worker was not ready after %s: %s", e.After, e.Detail)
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

	// where an external worker listens; nil for managed workers
	remote *endpoint
	// stopped is closed when the pool closes
	stopped chan struct{}
	started sync.Once
	// reporting is held while the state is taken and reported: two reports
	// must reach OnState in the order of the states they carry
	reporting sync.Mutex

	// With Preload: the process the workers are forked from, the directory
	// of its socket, and the lock under which it is started.
	preloading  sync.Mutex
	preloader   *supervisor.Process
	preloadDir  string
	preloadedAt string // the socket of the preloader that runs
	// the workers asked of a preloader and not known to be gone, by the name
	// of their connection; guarded by preloading
	forks map[string]*forked
	links atomic.Uint64 // what the names are made of

	mu      sync.Mutex
	procs   []*proc
	changed chan struct{} // closed and replaced whenever capacity may have changed
	closed  bool
}

// peer is what is at the other end of a link: a process the gateway started,
// or a worker that someone else runs.
type peer interface {
	// Done is closed when the worker is gone: its process exited, or its
	// connection ended.
	Done() <-chan struct{}
	// Kill ends a worker that broke the protocol.
	Kill()
	// Stop ends what the gateway owns of the worker.
	Stop(grace time.Duration)
	// Pid is the process id, or zero when the process is not the gateway's.
	Pid() int
	// ExitCode is the exit status of the process; zero for a connection.
	ExitCode() int
	// Ended says how it ended, for the logs and the readiness detail.
	Ended() string
}

// child is a worker the gateway started.
type child struct{ process *supervisor.Process }

func (c child) Done() <-chan struct{}    { return c.process.Done() }
func (c child) Kill()                    { c.process.Signal(syscall.SIGKILL) }
func (c child) Stop(grace time.Duration) { c.process.Stop(grace) }
func (c child) Pid() int                 { return c.process.Pid() }
func (c child) ExitCode() int {
	exitCode, _ := c.process.ExitCode()
	return exitCode
}
func (c child) Ended() string { return fmt.Sprintf("exited with status %d", c.ExitCode()) }

// forked is a worker that the preloader forked for a connection. The gateway
// did not start its process, and is not its parent: what it has of it is the
// connection, and what the preloader says of it, which is its process id and
// how it ended.
type forked struct {
	conn net.Conn
	// name is what the gateway calls the connection in its hello: the
	// preloader gives it back when it speaks of the worker made for it
	name string
	// from is the preloader that was asked for the worker
	from *supervisor.Process
	// over is closed when the worker is known to be gone: the preloader said
	// so, or is gone itself, or nothing was heard for a while after the
	// connection ended. The connection alone is not the sign of it: a
	// process that the worker started holds it open.
	over   chan struct{}
	ending sync.Once
	pid    atomic.Int64
	// how the worker ended, set before over is closed
	exitCode int
	how      string
}

func (f *forked) Done() <-chan struct{} { return f.over }
func (f *forked) Pid() int              { return int(f.pid.Load()) }
func (f *forked) linkName() string      { return f.name }

// end says that the worker is gone, and how. The first to say so is heard.
func (f *forked) end(exitCode int, how string) {
	f.ending.Do(func() {
		f.exitCode, f.how = exitCode, how
		close(f.over)
	})
}

// ExitCode is the status the preloader gave for the worker, as a shell has
// it: 128 plus the signal for one that was killed. It is 1 when nothing was
// said.
func (f *forked) ExitCode() int {
	select {
	case <-f.over:
		return f.exitCode
	default:
		return 1
	}
}

func (f *forked) Ended() string {
	select {
	case <-f.over:
		return f.how
	default:
		return "ended"
	}
}

// announce takes the process id of the worker: from the preloader, as soon
// as the worker is forked, and from the worker when it is ready.
func (f *forked) announce(pid int) {
	if pid > 1 && pid != os.Getpid() {
		f.pid.Store(int64(pid))
	}
}

// Kill ends the worker: its connection, which a worker that runs takes for
// the word to stop, and its process, for one that does not, with what the
// process started. The worker leads a process group of its own, which exists
// before its process id is told.
func (f *forked) Kill() {
	f.conn.Close()
	pid := f.Pid()
	if pid == 0 {
		return
	}
	if syscall.Kill(-pid, syscall.SIGKILL) == nil {
		return
	}
	select {
	case <-f.over: // the number may be another process's by now
	default:
		syscall.Kill(pid, syscall.SIGKILL) // nolint: errcheck
	}
}

func (f *forked) Stop(time.Duration) { f.Kill() }

// report is what a preloader says of one of its workers.
type report struct {
	T    string `json:"t"`
	Link string `json:"link"`
	PID  int    `json:"pid"`
	// how the worker ended: one of the two, or neither when the preloader
	// was not told
	Status *int `json:"status"`
	Signal *int `json:"signal"`
}

// The types of a report.
const (
	reportForked = "forked"
	reportExited = "exited"
)

// connected is an external worker: all the gateway has of it is the
// connection, and all it can end.
type connected struct {
	conn net.Conn
	// over is closed when the connection has been read to its end
	over chan struct{}
}

func (c connected) Done() <-chan struct{} { return c.over }
func (c connected) Kill()                 { c.conn.Close() }
func (c connected) Stop(time.Duration)    { c.conn.Close() }
func (c connected) Pid() int              { return 0 }
func (c connected) ExitCode() int         { return 0 }
func (c connected) Ended() string         { return "closed the connection" }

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
	conn net.Conn
	// writing is held by whoever writes a frame: a lock that a call can stop
	// waiting for when its time is over
	writing chan struct{}
	// kill ends what is at the other end, when the link is of no use
	kill func()
	// stall is how long a write may make no progress before the link is
	// given up; not positive for never
	stall time.Duration
	// limit, when set, is a time no write may pass, in nanoseconds since
	// the epoch: the pool is closing
	limit  atomic.Int64
	broken atomic.Bool

	// The end of a call interrupts its write from another goroutine, by a
	// write deadline that has passed. turn says which write is the current
	// one: an interruption that comes late, when its write is over, finds
	// another turn and does nothing, so that it cannot end the write of the
	// call that follows. interrupting guards turn and interrupted.
	interrupting sync.Mutex
	turn         uint64
	interrupted  bool
	// timed says that a write deadline is set on the connection, or may
	// be. It is read and written by the holder of writing.
	timed bool
}

// errLinkBroken is a link on which a frame was cut: nothing more can be
// sent on it.
var errLinkBroken = errors.New("the connection to the worker is broken")

// errFinishing is returned by send when the call ended while its frame was
// being written: the caller is not held, and the rest of the frame goes out
// behind it. The worker gets the event whole, and after it what follows.
var errFinishing = errors.New("the call ended while its event was written: the rest follows")

// controlTimeout bounds the sending of a frame that no call waits for: a
// hello, a cancel, a drain.
const controlTimeout = 2 * time.Second

// DefaultStallTimeout is how long a write to a worker may make no progress
// before the worker is given up: frozen, or on a host that is gone.
//
// A worker that is busy with code that does not let it read looks the same
// from here: an async function that blocks its event loop takes nothing for
// as long as that code runs. One that does so for longer than this time is
// ended by the first call that waits to be written to it, which is why the
// configuration can change the time (workload.stallTimeout).
const DefaultStallTimeout = 20 * time.Second

// NoStallTimeout, as a stall timeout, never gives a worker up for taking
// nothing. A worker that is truly frozen is then found only by what else
// bounds a call: its deadline, and the stop of the gateway.
const NoStallTimeout time.Duration = -1

// send writes a frame. It returns when the frame is written or when ctx
// ends, whichever comes first: a call is never held past its deadline, or
// after its client left, by a worker that is slow to read.
//
// The end of the call is not the end of the write. A frame of which a part
// went out cannot be taken back, and nothing can follow it but its rest: so
// the rest is written behind the caller, who gets errFinishing, and then
// after, if there is one, the frame that tells the worker what became of the
// call. The other calls on the link go on. The link is given up only when a
// write makes no progress for the stall timeout, or when the pool closes:
// that is a worker that does not read at all, and not one that was busy.
func (l *link) send(ctx context.Context, header any, body []byte, after any) error {
	select {
	case l.writing <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	release := func() { <-l.writing }
	if l.broken.Load() {
		release()
		return errLinkBroken
	}
	frame, err := frameBuffers(header, body)
	if err != nil {
		release()
		return err
	}
	until, bounded := ctx.Deadline()
	if limit := l.limit.Load(); limit != 0 && (!bounded || time.Unix(0, limit).Before(until)) {
		until, bounded = time.Unix(0, limit), true
	}
	if bounded || l.timed {
		l.conn.SetWriteDeadline(until) // nolint: errcheck
		l.timed = bounded
	}
	l.closing(until)
	// a context that ends without a deadline, as when the client leaves,
	// ends the wait for the write too
	l.interrupting.Lock()
	l.turn++
	turn := l.turn
	l.interrupting.Unlock()
	stop := context.AfterFunc(ctx, func() {
		l.interrupting.Lock()
		if l.turn == turn {
			l.conn.SetWriteDeadline(time.Now()) // nolint: errcheck
			l.interrupted = true
		}
		l.interrupting.Unlock()
	})
	written, err := frame.WriteTo(l.conn) // frame is now what is left of it
	stop()
	l.interrupting.Lock()
	l.turn++ // an interruption that starts now is too late for this write
	if l.interrupted {
		l.interrupted, l.timed = false, true
	}
	l.interrupting.Unlock()
	if err == nil {
		release()
		return nil
	}
	var timeout net.Error
	if !errors.As(err, &timeout) || !timeout.Timeout() {
		// the connection itself failed
		l.fail()
		release()
		return err
	}
	if written == 0 {
		release()
		return err // nothing of the frame went out: the link is as it was
	}
	// The time of the call is over with a part of its frame on the way. The
	// lock goes to the one that finishes it.
	go l.finish(frame, after, release)
	return errFinishing
}

// finish writes the rest of a frame whose call has ended, and the frame that
// follows it, then lets the link go. It gives the link up when the worker
// takes nothing for the stall timeout.
func (l *link) finish(rest net.Buffers, after any, release func()) {
	defer release()
	write := func(frame net.Buffers) bool {
		for len(frame) > 0 {
			var until time.Time // zero: for as long as it takes
			if l.stall > 0 {
				until = time.Now().Add(l.stall)
			}
			closing := l.limit.Load()
			if closing != 0 && (until.IsZero() || time.Unix(0, closing).Before(until)) {
				until = time.Unix(0, closing)
			}
			l.conn.SetWriteDeadline(until) // nolint: errcheck
			l.timed = true
			l.closing(until)
			written, err := frame.WriteTo(l.conn) // frame is now what is left of it
			if err == nil {
				return true
			}
			var timeout net.Error
			slow := written > 0 && errors.As(err, &timeout) && timeout.Timeout()
			if slow && (closing == 0 || time.Now().Before(time.Unix(0, closing))) {
				continue // it reads, slowly: it is given the time again
			}
			// nothing was taken in all that time, or the connection failed,
			// or the pool is closing
			l.fail()
			return false
		}
		return true
	}
	if !write(rest) || after == nil {
		return
	}
	if frame, err := frameBuffers(after, nil); err == nil {
		write(frame)
	}
}

// fail gives the link up.
func (l *link) fail() {
	if l.broken.CompareAndSwap(false, true) {
		l.kill()
	}
}

// interrupt lets no write last beyond until, one that is blocked now
// included.
func (l *link) interrupt(until time.Time) {
	l.limit.Store(until.UnixNano())
	l.conn.SetWriteDeadline(until) // nolint: errcheck
}

// closing is called by a writer that has just set its deadline to until
// (zero for none): when the pool began to close meanwhile, the time it set
// for every write is put back in place of a later one. interrupt stores its
// limit before it sets the deadline, so whichever of the two comes last, no
// write is left with more time than the pool gives.
func (l *link) closing(until time.Time) {
	limit := l.limit.Load()
	if limit == 0 {
		return
	}
	if bound := time.Unix(0, limit); until.IsZero() || bound.Before(until) {
		l.conn.SetWriteDeadline(bound) // nolint: errcheck
		l.timed = true
	}
}

// ErrSlowReader ends a stream whose reader fell too far behind, on a
// connection that carries other calls.
var ErrSlowReader = errors.New("worker: the stream is read too slowly")

// DefaultStreamBacklog is how much of a stream may wait to be read, on a
// connection that carries several calls at a time.
const DefaultStreamBacklog = 8 << 20

// backlog holds the chunks of one stream between the reader of the
// connection, which must never wait for the reader of one call, and that
// reader. It is bounded in bytes; a chunk is always taken when nothing waits,
// whatever its size.
type backlog struct {
	limit int

	mu     sync.Mutex
	chunks [][]byte
	size   int
	ended  bool
	wake   chan struct{}
}

func newBacklog(limit int) *backlog {
	return &backlog{limit: limit, wake: make(chan struct{}, 1)}
}

func (b *backlog) signal() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// push adds a chunk. It reports false when the chunk does not fit: the
// reader of the stream is too far behind.
func (b *backlog) push(chunk []byte) bool {
	b.mu.Lock()
	if b.ended {
		b.mu.Unlock()
		return true // nobody reads any more
	}
	if len(b.chunks) > 0 && b.size+len(chunk) > b.limit {
		b.mu.Unlock()
		return false
	}
	b.chunks = append(b.chunks, chunk)
	b.size += len(chunk)
	b.mu.Unlock()
	b.signal()
	return true
}

// end says that no chunk follows; drop is true to forget those that wait.
func (b *backlog) end(drop bool) {
	b.mu.Lock()
	b.ended = true
	if drop {
		b.chunks, b.size = nil, 0
	}
	b.mu.Unlock()
	b.signal()
}

// pump passes the chunks on to the reader of the call, and closes out when
// the stream has ended. When the reader is gone it goes on to the end,
// without passing anything.
func (b *backlog) pump(out chan<- []byte, gone <-chan struct{}) {
	defer close(out)
	passing := true
	for {
		b.mu.Lock()
		if len(b.chunks) == 0 {
			ended := b.ended
			b.mu.Unlock()
			if ended {
				return
			}
			<-b.wake
			continue
		}
		chunk := b.chunks[0]
		b.chunks[0] = nil
		b.chunks = b.chunks[1:]
		b.size -= len(chunk)
		b.mu.Unlock()
		if !passing {
			continue
		}
		select {
		case out <- chunk:
		case <-gone:
			passing = false
		}
	}
}

// proc is one worker: a process and its link, replaced when it restarts.
type proc struct {
	id int

	// the fields below are guarded by Pool.mu
	process     peer
	link        *link
	state       procState
	stage       string
	concurrency int
	// failure is why the last connection to an external worker was of no
	// use, when the worker said so
	failure string
	// last is how the last connection to an external worker ended, kept
	// until the worker is ready again: what the gateway waits for next,
	// a connection that is refused, would otherwise hide it
	last     string
	inflight int
	pending  map[string]*call
	initErr  *InitError
	initDone chan struct{} // closed when the worker is ready or failed to become so
	backoff  supervisor.Backoff
	// late is how many of its calls were given up AbandonTimeout ago or
	// more: with any, the worker is replaced once none of its calls is
	// waited for. retiring: it is given no new call, to get there, until
	// patience runs out. outlasting is how many calls lasted longer than
	// that and are still waited for: while there are any, it is not kept
	// from new calls again. ending: it is being ended.
	late       int
	outlasting int
	retiring   bool
	ending     bool
	patience   *time.Timer
}

// waitingFor says what an external worker that is not ready is at, and how
// its last connection ended: the next attempt, a connection that is refused
// or a worker that starts again, would otherwise hide why the one before it
// was of no use. The caller holds Pool.mu.
func (w *proc) waitingFor() string {
	if w.last == "" || w.last == w.stage {
		return w.stage
	}
	return w.stage + " (before that: " + w.last + ")"
}

// call is an event waiting for its answer.
type call struct {
	link   *link           // where the event was sent
	first  chan callResult // the response, or the head of a stream
	stream chan []byte     // the chunks of a streamed response
	gone   chan struct{}   // closed when the caller stopped waiting
	// queue holds the chunks on their way to stream when the connection
	// carries several calls; nil when the call has the connection to itself,
	// and its stream is paced by whoever reads it
	queue *backlog
	// cut is closed when the gateway ends the stream itself, for a reader
	// that is too slow: who writes to that reader stops waiting for it
	cut     chan struct{}
	leaving sync.Once
	// guarded by Pool.mu
	abandoned bool
	streaming bool
	streamErr error
	// overdue runs when the worker was left with the call for too long, and
	// late says that it did
	overdue *time.Timer
	late    bool
	// outlasted: it was waited for when the worker was given calls again,
	// and is one of those the worker counts as outlasting
	outlasted bool
}

// leave says that nobody reads the answer of the call any more, whatever has
// become of the call: answered, cut, or still in flight. What passes its
// stream on stops waiting for a reader.
func (c *call) leave() {
	c.leaving.Do(func() { close(c.gone) })
}

// end closes the stream of the call, once what waits in its queue was read.
func (c *call) end() {
	if c.queue != nil {
		c.queue.end(false)
		return
	}
	close(c.stream)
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
	if opts.RetryPeriod <= 0 {
		opts.RetryPeriod = time.Second
	}
	if opts.StreamBacklog <= 0 {
		opts.StreamBacklog = DefaultStreamBacklog
	}
	if opts.StallTimeout == 0 {
		opts.StallTimeout = DefaultStallTimeout
	}
	pool := &Pool{opts: opts, changed: make(chan struct{}), stopped: make(chan struct{})}
	if opts.Address != "" {
		// an address that cannot be read connects to nothing: Start says so
		if remote, err := parseAddress(opts.Address); err == nil {
			pool.remote = &remote
		}
		pool.opts.Workers = 1
	}
	return pool
}

// external reports whether the worker is one the gateway connects to.
func (p *Pool) external() bool { return p.opts.Address != "" }

// Start starts every worker and waits until all of them are ready. It
// returns an *InitError when one fails to initialise. An external worker is
// connected to, and waited for however often it has to be tried: Start
// returns a *NotReadyError when InitTimeout passes first.
func (p *Pool) Start(ctx context.Context) error {
	if p.external() && p.remote == nil {
		_, err := parseAddress(p.opts.Address)
		return err
	}
	began := time.Now()
	p.mu.Lock()
	for id := range p.opts.Workers {
		p.procs = append(p.procs, &proc{id: id})
	}
	procs := append([]*proc(nil), p.procs...)
	p.mu.Unlock()

	if p.external() {
		worker := procs[0]
		p.mu.Lock()
		worker.state, worker.stage = procStarting, "connecting to "+p.remote.String()
		worker.concurrency = 1
		worker.pending = map[string]*call{}
		// one wait for all the attempts it takes
		worker.initDone = make(chan struct{})
		p.mu.Unlock()
		p.notify()
		go p.reconnect(worker, 0)
	} else {
		for index, worker := range procs {
			if err := p.launch(worker); err != nil {
				if initErr := p.initFailure(procs[:index]); initErr != nil {
					return initErr
				}
				return fmt.Errorf("starting worker %d: %w", worker.id, err)
			}
		}
		p.started.Do(p.onStarted)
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
			if p.external() {
				p.mu.Lock()
				detail := worker.waitingFor()
				p.mu.Unlock()
				return &NotReadyError{After: time.Since(began).Round(time.Millisecond), Detail: detail}
			}
			return &InitError{WorkerID: worker.id, Message: fmt.Sprintf("not ready after %s", p.opts.InitTimeout)}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// launch starts the process of a worker and the goroutines that serve it.
func (p *Pool) launch(worker *proc) error {
	if p.opts.Preload != nil {
		return p.fork(worker)
	}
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

	if err := p.attach(worker, conn, child{process}, make(chan struct{})); err != nil {
		return err
	}
	p.opts.Logger.Debug("worker started", "worker_id", worker.id, "pid", process.Pid())
	return nil
}

// initFailure looks for the reason why a worker could not be asked of the
// preloader, among the workers that were. A function that cannot be loaded
// ends the preloader, which tells the first worker why: the workers after it
// find a process that is gone, and that is not what went wrong. The worker
// that was told has a moment to hear it.
func (p *Pool) initFailure(launched []*proc) *InitError {
	if p.opts.Preload == nil {
		return nil
	}
	patience := time.After(time.Second)
	for _, worker := range launched {
		p.mu.Lock()
		initDone := worker.initDone
		p.mu.Unlock()
		select {
		case <-initDone:
			p.mu.Lock()
			initErr := worker.initErr
			p.mu.Unlock()
			if initErr != nil {
				return initErr
			}
		case <-patience:
			return nil
		}
	}
	return nil
}

// preloadDialTime bounds the wait for the preloader to listen: it does so
// before it loads the function, as soon as its interpreter runs.
const preloadDialTime = 30 * time.Second

// exitReportGrace is the least time the preloader has to say how a worker
// ended, once the connection of the worker has: it is told of the exit at
// once, and asks every second besides.
const exitReportGrace = 2 * time.Second

// fork asks the preloader for a worker: a connection to its socket, for
// which it forks a copy of itself. The preloader is started when it does
// not run: at the start of the pool, and again after it exited.
func (p *Pool) fork(worker *proc) error {
	process, socket, err := p.preload()
	if err != nil {
		return err
	}
	var conn net.Conn
	for deadline := time.Now().Add(preloadDialTime); ; {
		if conn, err = net.DialTimeout("unix", socket, dialTimeout); err == nil {
			break
		}
		select {
		case <-process.Done():
			exitCode, _ := process.ExitCode()
			return fmt.Errorf("the process that loads the function exited with status %d", exitCode)
		case <-p.stopped:
			return errClosed
		case <-time.After(10 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the process that loads the function does not listen: %w", err)
		}
	}
	other := &forked{
		conn: conn, from: process, over: make(chan struct{}),
		name: strconv.FormatUint(p.links.Add(1), 10),
	}
	// Known before the preloader hears its name: what is said of it finds
	// it. And known before the preloader is looked at: one that exits from
	// here on takes this worker along, in watchPreloader.
	p.preloading.Lock()
	if p.forks == nil {
		p.forks = map[string]*forked{}
	}
	p.forks[other.name] = other
	p.preloading.Unlock()
	select {
	case <-process.Done():
		p.forget(other)
		conn.Close()
		exitCode, _ := process.ExitCode()
		return fmt.Errorf("the process that loads the function exited with status %d", exitCode)
	default:
	}
	readDone := make(chan struct{})
	if err := p.attach(worker, conn, other, readDone); err != nil {
		// the connection is closed, and nobody reads it: the worker, if one
		// is forked for it, is still seen to its end
		close(readDone)
		go p.follow(other, readDone)
		return err
	}
	go p.follow(other, readDone)
	p.opts.Logger.Debug("worker asked of the preloader", "worker_id", worker.id)
	return nil
}

// follow waits for a forked worker to be gone. The preloader says so. The
// end of the connection is not the exit of the worker: one with an event
// loop closes its connection first, and then runs what the function
// registered to run at exit, a flush of telemetry for one. It has the time a
// worker has to stop, as a worker the gateway started has. A worker of which
// nothing is said in that time is taken for gone, and made so.
func (p *Pool) follow(other *forked, readDone <-chan struct{}) {
	select {
	case <-other.over:
	case <-readDone:
		select {
		case <-other.over:
		case <-time.After(max(p.opts.StopGrace, exitReportGrace)):
			other.Kill()
			other.end(1, "closed its connection")
		}
	}
	other.Kill() // what the worker left behind in its group
	p.forget(other)
}

func (p *Pool) forget(other *forked) {
	p.preloading.Lock()
	delete(p.forks, other.name)
	p.preloading.Unlock()
}

// preload returns the preloader that runs, with its socket, and starts one
// when none does.
func (p *Pool) preload() (*supervisor.Process, string, error) {
	p.preloading.Lock()
	defer p.preloading.Unlock()
	select {
	case <-p.stopped:
		return nil, "", errClosed
	default:
	}
	if p.preloader != nil {
		select {
		case <-p.preloader.Done():
		default:
			return p.preloader, p.preloadedAt, nil
		}
	}
	if p.preloadDir == "" {
		// a directory of the gateway's own, for a socket nobody else reaches
		dir, err := os.MkdirTemp("", "dhgateway-")
		if err != nil || len(dir) > 80 {
			// the path of a socket has about a hundred bytes
			if err == nil {
				os.Remove(dir)
			}
			if dir, err = os.MkdirTemp("/tmp", "dhgateway-"); err != nil {
				return nil, "", fmt.Errorf("preload needs a directory it can write to, for the socket the workers are "+
					"asked for on: the one TMPDIR names, or /tmp: %w", err)
			}
		}
		p.preloadDir = dir
	}
	socket := filepath.Join(p.preloadDir, "preload.sock")
	os.Remove(socket) // nolint: errcheck
	reports, theirs, err := os.Pipe()
	if err != nil {
		return nil, "", err
	}
	process, err := supervisor.Start(supervisor.Spec{
		Argv: p.opts.Preload(socket), Env: p.opts.Env, Dir: p.opts.Dir, ExtraFiles: []*os.File{theirs},
	})
	theirs.Close()
	if err != nil {
		reports.Close()
		return nil, "", err
	}
	p.preloader, p.preloadedAt = process, socket
	p.opts.Logger.Debug("preloader started", "pid", process.Pid())
	heard := make(chan struct{})
	go func() {
		defer close(heard)
		p.hear(reports)
	}()
	go p.watchPreloader(process, reports, heard)
	return process, socket, nil
}

// hear takes what a preloader says of its workers, until its pipe ends.
func (p *Pool) hear(reports *os.File) {
	reader := bufio.NewReader(reports)
	for {
		raw, _, err := readFrame(reader, MaxHeaderSize)
		if err != nil {
			return
		}
		said := report{}
		if err := json.Unmarshal(raw, &said); err != nil {
			continue
		}
		p.preloading.Lock()
		other := p.forks[said.Link]
		p.preloading.Unlock()
		if other == nil {
			continue // of a worker the gateway has given up already
		}
		switch said.T {
		case reportForked:
			other.announce(said.PID)
		case reportExited:
			switch {
			case said.Signal != nil:
				other.end(128+*said.Signal, fmt.Sprintf("was ended by signal %d", *said.Signal))
			case said.Status != nil:
				other.end(*said.Status, fmt.Sprintf("exited with status %d", *said.Status))
			case said.PID == 0:
				other.end(1, "could not be forked")
			default:
				other.end(1, "ended")
			}
		}
	}
}

// watchPreloader waits for the preloader to exit. The workers it forked are
// not its to take along, and would go on without anything to replace them:
// they are ended with it, and the pool starts over, with a preloader that
// loads the function again.
func (p *Pool) watchPreloader(process *supervisor.Process, reports *os.File, heard <-chan struct{}) {
	<-process.Done()
	select {
	case <-p.stopped:
	default:
		exitCode, _ := process.ExitCode()
		p.opts.Logger.Error("the process that holds the function for its workers exited", "exit_code", exitCode)
		process.Stop(0) // what is left of its group
	}
	// What it said last may still be in the pipe, the process id of a worker
	// it had just forked for one. A process that it left behind may hold the
	// pipe open, as it may hold a connection: the wait is bounded.
	select {
	case <-heard:
	case <-time.After(lastFramesGrace):
	}
	reports.Close()
	p.endForks(process)
}

// endForks ends the workers that a preloader left behind when it exited. Each
// is in a process group of its own, so the end of the preloader's did not
// reach them. None of them is waited for.
func (p *Pool) endForks(process *supervisor.Process) {
	p.preloading.Lock()
	var left []*forked
	for _, other := range p.forks {
		if other.from == process {
			left = append(left, other)
		}
	}
	p.preloading.Unlock()
	for _, other := range left {
		other.Kill()
		other.end(1, "ended with the process it was forked from")
	}
}

func (p *Pool) onStarted() {
	if p.opts.OnStarted != nil {
		p.opts.OnStarted()
	}
}

// attach greets a worker on a new connection and serves it from there on.
// readDone is closed when the connection has been read to its end.
func (p *Pool) attach(worker *proc, conn net.Conn, other peer, readDone chan struct{}) error {
	// hello is the first frame on the link: it goes out before the link can
	// be seen by anything else
	connection := &link{conn: conn, writing: make(chan struct{}, 1), kill: other.Kill, stall: p.opts.StallTimeout}
	workerID := worker.id
	hello := outFrame{T: frameHello, V: ProtocolVersion, WorkerID: &workerID, MaxFrame: p.opts.MaxFrameSize}
	if named, is := other.(interface{ linkName() string }); is {
		hello.Link = named.linkName()
	}
	greeting, greeted := context.WithTimeout(context.Background(), controlTimeout)
	err := connection.send(greeting, hello, nil, nil)
	greeted()
	if err != nil {
		other.Stop(time.Second)
		conn.Close()
		return err
	}

	p.mu.Lock()
	if p.closed {
		// the pool was closed while the worker was starting
		p.mu.Unlock()
		other.Stop(time.Second)
		conn.Close()
		return errClosed
	}
	worker.process, worker.link = other, connection
	worker.state, worker.stage = procStarting, "starting"
	worker.concurrency, worker.inflight = 1, 0
	worker.late, worker.outlasting, worker.retiring, worker.ending = 0, 0, false, false
	worker.pending = map[string]*call{}
	worker.initErr = nil
	if !p.external() {
		// an external worker is waited for through all its attempts
		worker.initDone = make(chan struct{})
	}
	initDone := worker.initDone
	p.mu.Unlock()

	go func() {
		defer close(readDone)
		p.read(worker, conn, other, initDone)
	}()
	go p.watch(worker, conn, other, initDone, readDone)
	p.notify()
	return nil
}

// dialTimeout bounds one attempt to connect to an external worker.
const dialTimeout = 5 * time.Second

// reconnect connects to the external worker, after delay, and tries again
// until it is connected or the pool closes. A worker that is not there yet,
// or not there any more, is one that its own container is starting.
func (p *Pool) reconnect(worker *proc, delay time.Duration) {
	for {
		select {
		case <-p.stopped:
			return
		case <-time.After(delay):
		}
		delay = p.opts.RetryPeriod
		// A worker whose host is gone says nothing, and closes nothing: the
		// probes find out in about half a minute, where the defaults take
		// minutes. They mean nothing on a Unix socket.
		dialer := net.Dialer{Timeout: dialTimeout, KeepAliveConfig: net.KeepAliveConfig{
			Enable: true, Idle: 10 * time.Second, Interval: 5 * time.Second, Count: 3,
		}}
		conn, err := dialer.Dial(p.remote.network, p.remote.address)
		if err == nil {
			over := make(chan struct{})
			err = p.attach(worker, conn, connected{conn: conn, over: over}, over)
			if err == nil {
				p.opts.Logger.Debug("connected to the worker", "address", p.remote.String())
				p.started.Do(p.onStarted)
				return
			}
			if errors.Is(err, errClosed) {
				return
			}
		}
		p.mu.Lock()
		stage := "connecting to " + p.remote.String() + ": " + err.Error()
		changed := worker.stage != stage
		worker.stage = stage
		p.mu.Unlock()
		if changed {
			p.notify()
		}
	}
}

// errClosed is returned by launch when the pool is closed.
var errClosed = errors.New("the pool is closed")

// lastFramesGrace bounds the wait for the reader of a worker that exited to
// reach the end of its connection.
const lastFramesGrace = 500 * time.Millisecond

// read handles the frames of one incarnation of a worker until its
// connection ends.
func (p *Pool) read(worker *proc, conn net.Conn, process peer, initDone chan struct{}) {
	// small frames come several to a read
	reader := bufio.NewReaderSize(conn, 64*1024)
	for {
		raw, body, err := readFrame(reader, p.opts.MaxFrameSize)
		if err != nil {
			if errors.Is(err, ErrFrame) {
				p.invalid(worker, process, err)
			}
			return // the exit of the process is handled by watch
		}
		frame, err := decodeHeader(raw)
		if err != nil {
			p.invalid(worker, process, err)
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
				process.Kill()
				return
			}
			p.mu.Lock()
			worker.state, worker.stage = procReady, "ready"
			worker.concurrency = max(frame.Concurrency, 1)
			worker.backoff.Reset()
			worker.last = ""
			p.signalChanged()
			p.mu.Unlock()
			if announced, is := process.(interface{ announce(pid int) }); is {
				announced.announce(frame.PID)
			}
			// reported before Start is let go: who waits for the start
			// finds the state that ended the wait
			p.notify()
			closeOnce(initDone)
			p.opts.Logger.Debug("worker ready", "worker_id", worker.id, "pid", frame.PID, "concurrency", frame.Concurrency)
		case frameFatal:
			p.failInit(worker, initDone, &InitError{WorkerID: worker.id, Message: frame.Message, Traceback: frame.Traceback})
			if p.external() {
				// it says it cannot serve: the connection is of no use
				process.Kill()
				return
			}
		case frameResponse, frameChunk, frameEnd, frameError:
			p.answer(worker, frame, body)
		}
		// unknown frame types are ignored
	}
}

// invalid ends a worker that sent what is not a frame of the protocol, and
// keeps why: it is the gateway that closes the connection, not the worker.
func (p *Pool) invalid(worker *proc, process peer, err error) {
	p.opts.Logger.Error("worker sent an invalid frame", "worker_id", worker.id, "error", err.Error())
	p.mu.Lock()
	worker.failure = "the worker sent an invalid frame, and the gateway closed the connection: " + err.Error()
	p.mu.Unlock()
	process.Kill()
}

func closeOnce(ch chan struct{}) {
	select {
	case <-ch:
	default:
		close(ch)
	}
}

func (p *Pool) failInit(worker *proc, initDone chan struct{}, initErr *InitError) {
	if p.external() {
		// Not the end of the wait: its container starts the worker again,
		// and the gateway connects again. Why it failed is what the
		// readiness says meanwhile.
		p.opts.Logger.Error("the worker failed to initialise", "error", initErr.Message, "traceback", initErr.Traceback)
		p.mu.Lock()
		worker.failure = "the worker failed to initialise: " + initErr.Message
		p.mu.Unlock()
		return
	}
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
		p.release(worker, frame.ID)
		if pending.overdue != nil {
			pending.overdue.Stop()
		}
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
			pending.end()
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
			pending.end()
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
				StreamCut: pending.cut,
			}}
			if pending.queue != nil {
				go pending.queue.pump(pending.stream, pending.gone)
			}
		}
		switch {
		case len(body) == 0:
		case pending.queue != nil:
			// The connection carries other calls: their answers are not
			// kept waiting for the reader of this one. What it has not
			// read waits in a queue of its own, up to a bound.
			if !pending.queue.push(body) {
				p.overflow(worker, frame.ID, pending)
			}
		default:
			// the call has the connection to itself: the worker writes as
			// fast as its stream is read
			select {
			case pending.stream <- body:
			case <-pending.gone:
			}
		}
	case frameEnd:
		if streaming {
			pending.end()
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
func (p *Pool) watch(worker *proc, conn net.Conn, process peer, initDone, readDone chan struct{}) {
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
	exitCode := process.ExitCode()

	p.mu.Lock()
	wasReady := worker.state == procReady
	worker.state, worker.stage = procDead, "exited"
	failed := worker.pending
	worker.pending = map[string]*call{}
	worker.inflight = 0
	closed := p.closed
	if p.external() {
		// the link is gone, and the worker is waited for again
		worker.state, worker.stage = procStarting, "the worker "+process.Ended()
		if worker.failure != "" {
			worker.stage, worker.failure = worker.failure, ""
		}
		worker.last = worker.stage
		worker.process, worker.link = nil, nil
	} else {
		select {
		case <-initDone:
		default:
			worker.initErr = &InitError{WorkerID: worker.id, Message: process.Ended() + " before it was ready"}
			close(initDone)
		}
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
	if p.external() {
		// Whoever runs the worker starts it again: the gateway connects
		// again, at once when the worker was serving, and for as long as it
		// takes. That the worker is away is never why the gateway is not live.
		p.opts.Logger.Error("the connection to the worker was lost", "address", p.remote.String(), "was_ready", wasReady)
		delay = p.opts.RetryPeriod
		if wasReady {
			delay = 0
		}
		p.reconnect(worker, delay)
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
		if err == nil && p.opts.OnRestart != nil {
			p.opts.OnRestart()
		}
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
		pending.end()
	case abandoned:
	default:
		pending.first <- callResult{err: fmt.Errorf("%w: the worker exited", core.ErrUpstream)}
	}
}

// overflow ends a stream whose reader is too far behind, and tells the worker
// to stop producing it. The event keeps its place until the worker sends its
// last frame, as an abandoned one does.
func (p *Pool) overflow(worker *proc, id string, pending *call) {
	p.mu.Lock()
	if pending.abandoned {
		p.mu.Unlock()
		return
	}
	p.giveUp(worker, id, pending)
	pending.streamErr = fmt.Errorf("%w: more than %d bytes wait for a reader, on a worker that serves other calls on the same connection",
		ErrSlowReader, p.opts.StreamBacklog)
	p.mu.Unlock()
	p.opts.Logger.Warn("a stream is ended: its reader is too slow", "event_id", id, "backlog_bytes", p.opts.StreamBacklog)
	// The reader is not taken for gone: it gets what was passed on to it,
	// and then the end. Who is writing to it is told not to wait.
	close(pending.cut)
	pending.queue.end(true)
	// not from here: this is the reader of the connection, which waits for
	// no write
	go p.cancel(pending, id)
}

// cancel tells the worker that an event is not waited for any more. Best
// effort: a worker that reads nothing is not waited for either.
func (p *Pool) cancel(pending *call, id string) {
	ctx, done := context.WithTimeout(context.Background(), controlTimeout)
	defer done()
	pending.link.send(ctx, outFrame{T: frameCancel, ID: id}, nil, nil) // nolint: errcheck
}

// signalChanged wakes the calls waiting for capacity. The caller holds mu.
func (p *Pool) signalChanged() {
	close(p.changed)
	p.changed = make(chan struct{})
}

// notify reports the state of the pool. The state is taken and reported
// under one lock: reported from two places at the same time, an older state
// could otherwise arrive last, and stand until the next change.
func (p *Pool) notify() {
	if p.opts.OnState == nil {
		return
	}
	p.reporting.Lock()
	defer p.reporting.Unlock()
	p.opts.OnState(p.State())
}

// State returns the readiness of the pool.
func (p *Pool) State() State {
	p.mu.Lock()
	defer p.mu.Unlock()
	state := State{Total: len(p.procs)}
	stages := map[string]int{}
	var order []string
	for _, worker := range p.procs {
		if worker.link != nil && worker.state != procDead {
			state.Connected++
		}
		stage := worker.stage
		if worker.state == procReady {
			if !worker.retiring {
				state.Ready++
				continue
			}
			stage = "being replaced" // it takes no call
		}
		if stages[stage] == 0 {
			order = append(order, stage)
		}
		stages[stage]++
	}
	for index, stage := range order {
		if index > 0 {
			state.Detail += ", "
		}
		if p.external() {
			state.Detail += p.procs[0].waitingFor() // there is one
			continue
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
		if worker.state != procDead && worker.process != nil && worker.process.Pid() != 0 {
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
			if worker.retiring {
				continue
			}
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
	if worker.concurrency > 1 {
		pending.queue, pending.cut = newBacklog(p.opts.StreamBacklog), make(chan struct{})
	}
	if worker.link != connection || worker.state != procReady {
		// the worker died between acquire and now, and its slots with it
		p.mu.Unlock()
		return nil, fmt.Errorf("%w: the worker exited", core.ErrUpstream)
	}
	if _, duplicate := worker.pending[ev.ID]; duplicate {
		worker.inflight--
		p.signalChanged()
		p.retire(worker)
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
	err = connection.send(ctx, header, ev.Body, outFrame{T: frameCancel, ID: ev.ID})
	if err != nil {
		// how a call ends whose time was over before its event was written
		ended := func(closed bool) error {
			_, bounded := ctx.Deadline()
			switch {
			case ctx.Err() != nil:
				return contextError(ctx)
			case closed:
				return core.ErrShutdown
			case bounded:
				// the deadline of the call, a moment before its context says so
				return core.ErrTimeout
			}
			return fmt.Errorf("%w: %v", core.ErrUpstream, err)
		}
		if errors.Is(err, errFinishing) {
			// The worker gets the event all the same, whole, and after it
			// the word that nobody waits for it: the event keeps its place
			// until the worker has answered, as an abandoned one does.
			p.mu.Lock()
			if current, still := worker.pending[ev.ID]; still && current == pending {
				p.giveUp(worker, ev.ID, pending)
			}
			closed := p.closed
			p.mu.Unlock()
			pending.leave()
			return nil, ended(closed)
		}
		p.mu.Lock()
		if current, still := worker.pending[ev.ID]; still && current == pending {
			p.release(worker, ev.ID)
		}
		closed := p.closed
		p.mu.Unlock()
		var timeout net.Error
		switch {
		case errors.Is(err, ErrFrame):
			// the header alone is over the limit: nothing was written
			return nil, fmt.Errorf("%w: %v", core.ErrTooLarge, err)
		case ctx.Err() != nil, errors.As(err, &timeout) && timeout.Timeout():
			// the worker took nothing of the event in the time of the call
			return nil, ended(closed)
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
// handler that cannot be interrupted is still running: see giveUp.
func (p *Pool) abandon(worker *proc, id string, pending *call) {
	// Whatever has become of the call, nobody reads its answer from here
	// on: also when the worker has answered already, or when the gateway
	// cut the stream itself and chunks of it still wait to be passed on.
	pending.leave()
	p.mu.Lock()
	current, inFlight := worker.pending[id]
	if !inFlight || current != pending || pending.abandoned {
		p.mu.Unlock()
		return
	}
	p.giveUp(worker, id, pending)
	if pending.streaming {
		pending.streamErr = fmt.Errorf("the caller stopped reading the stream: %w", context.Canceled)
	}
	p.mu.Unlock()
	p.cancel(pending, id)
}

// release ends a call: its place is free. The caller holds mu.
func (p *Pool) release(worker *proc, id string) {
	if pending := worker.pending[id]; pending != nil {
		if pending.late {
			worker.late--
		}
		worker.unwait(pending)
	}
	delete(worker.pending, id)
	worker.inflight--
	p.signalChanged()
	p.retire(worker)
}

// unwait takes a call that is answered, or given up, from those that keep the
// worker from being held back again. The caller holds Pool.mu.
func (w *proc) unwait(pending *call) {
	if pending.outlasted {
		pending.outlasted = false
		w.outlasting--
	}
}

// giveUp marks a call that a worker handles as one that nobody waits for.
// It keeps its place until the worker answers it or, with AbandonTimeout,
// until the worker is replaced for not doing so. The caller holds mu.
func (p *Pool) giveUp(worker *proc, id string, pending *call) {
	pending.abandoned = true
	if worker.pending[id] == pending {
		worker.unwait(pending)
	}
	if p.opts.OnAbandoned != nil {
		p.opts.OnAbandoned()
	}
	if p.opts.AbandonTimeout > 0 && !p.external() {
		pending.overdue = time.AfterFunc(p.opts.AbandonTimeout, func() { p.overdue(worker, id, pending) })
	}
	p.retire(worker) // it may have been the last one waited for
}

// overdue has a worker replaced that still handles a call AbandonTimeout
// after it was given up. The worker takes no new call from here on, so that
// those it has can end, but not for longer than AbandonTimeout: see resume.
// While a call lasts that outlasted such a wait, the worker is not kept from new
// calls again: another wait would end as the first did.
func (p *Pool) overdue(worker *proc, id string, pending *call) {
	p.mu.Lock()
	// The worker may have answered, or have been replaced meanwhile: its
	// calls are then not this one.
	if p.closed || worker.pending[id] != pending {
		p.mu.Unlock()
		return
	}
	pending.late = true
	worker.late++
	if worker.retiring || worker.outlasting > 0 {
		p.retire(worker) // when nobody waits for any of its calls now
		p.mu.Unlock()
		return
	}
	worker.retiring = true
	connection := worker.link
	worker.patience = time.AfterFunc(p.opts.AbandonTimeout, func() { p.resume(worker, connection) })
	p.opts.Logger.Warn("a worker is to be replaced: it still handles a call that was given up",
		"worker_id", worker.id, "event_id", id, "after", p.opts.AbandonTimeout.String())
	p.retire(worker)
	p.mu.Unlock()
	p.notify()
}

// resume gives calls again to a worker that could not be replaced in time,
// because others of its calls are still waited for: one long call must not
// keep all the places of the worker out of use. It is replaced as soon as
// nobody waits for any of its calls.
func (p *Pool) resume(worker *proc, connection *link) {
	p.mu.Lock()
	if p.closed || worker.link != connection || !worker.retiring || worker.ending {
		p.mu.Unlock()
		return
	}
	worker.retiring = false
	for _, pending := range worker.pending {
		if !pending.abandoned {
			pending.outlasted = true
			worker.outlasting++
		}
	}
	p.opts.Logger.Warn("a worker takes calls again before it is replaced: others of its calls are still waited for",
		"worker_id", worker.id, "after", p.opts.AbandonTimeout.String())
	p.signalChanged()
	p.mu.Unlock()
	p.notify()
}

// retire ends a worker that is to be replaced, once none of its calls is
// waited for: watch then starts it again. A worker that has answered the
// calls it was to be replaced for is left as it is. The caller holds mu.
func (p *Pool) retire(worker *proc) {
	if worker.late == 0 && !worker.retiring || worker.ending || p.closed || worker.state != procReady {
		return
	}
	if worker.late == 0 {
		worker.retiring = false
		worker.patience.Stop()
		p.signalChanged()
		go p.notify()
		return
	}
	// a call that has its place and is not yet among the pending ones is
	// waited for
	waited := worker.inflight
	for _, pending := range worker.pending {
		if pending.abandoned {
			waited--
		}
	}
	if waited > 0 {
		return
	}
	worker.retiring, worker.ending = true, true
	worker.patience.Stop()
	process := worker.process
	go func() {
		p.notify()
		process.Stop(p.opts.StopGrace)
	}()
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
	close(p.stopped)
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
			// What is said to a worker at the end is not waited for: one
			// that reads nothing would keep the gateway from stopping. The
			// time also ends a write that is blocked now.
			until := time.Now().Add(controlTimeout)
			if deadline, bounded := ctx.Deadline(); bounded && deadline.Before(until) {
				until = deadline
			}
			connection.interrupt(until)
			saying, said := context.WithDeadline(context.Background(), until)
			defer said()
			connection.send(saying, outFrame{T: frameDrain}, nil, nil) // nolint: errcheck
			if p.external() {
				// The worker is not the gateway's to stop: it is told that
				// no event follows, and left to whoever runs it.
				process.Stop(0)
				return
			}
			connection.send(saying, outFrame{T: frameStop, DeadlineMs: &grace}, nil, nil) // nolint: errcheck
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
	p.preloading.Lock()
	preloader, dir := p.preloader, p.preloadDir
	p.preloading.Unlock()
	if preloader != nil {
		// Its workers are gone, or go with its group. It is asked to stop,
		// and has the time of a worker to do so: what the function
		// registered to run at the exit of the process that loaded it runs
		// there, and nowhere else.
		grace := p.opts.StopGrace
		if deadline, bounded := ctx.Deadline(); bounded {
			grace = min(grace, max(time.Until(deadline), 0))
		}
		preloader.Stop(grace)
		// the workers it did not wait for, when its time was up
		p.endForks(preloader)
	}
	if dir != "" {
		os.RemoveAll(dir) // nolint: errcheck
	}
	return nil
}
