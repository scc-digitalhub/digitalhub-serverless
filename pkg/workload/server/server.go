// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package server is the workload that already serves the protocol of the
// interfaces: an HTTP server, a gRPC server, or both. The gateway relays to
// it and never sends it events. The server is managed, when the gateway
// starts it from a command, or external, when something else does: another
// container of the pod, in the sidecar topology.
// See docs/design/serverless-gateway.md, sections 6.6.3, 6.6.6 and 6.6.7.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/supervisor"
)

// Gate is a readiness gate of the workload.
type Gate string

// The gates a server workload decides, in the order they pass.
const (
	GateStarted     Gate = "started"
	GateInitialized Gate = "initialized"
	GateWarm        Gate = "warm"
)

// State is the state of a gate, with the values of the health endpoint.
type State string

// States of a gate.
const (
	Pending State = "pending"
	Passed  State = "passed"
	Failed  State = "failed"
	Skipped State = "skipped"
)

// Protocols, which decide what "ready" means when the configuration does not.
const (
	ProtocolHTTP          = "http"
	ProtocolOpenAI        = "openai"
	ProtocolOpenInference = "openinference"
	ProtocolExtProc       = "extproc"
)

// Defaults of the readiness checks.
const (
	DefaultPeriod           = time.Second
	DefaultCheckTimeout     = time.Second
	DefaultFailureThreshold = 3
	DefaultWarmupTimeout    = 5 * time.Minute
)

// maxFailedRestarts is the number of restarts in a row that did not bring a
// server back to ready, after which the gateway is reported as not live.
const maxFailedRestarts = 5

// stopGrace is how long a managed server has to exit when Close is given no
// deadline.
const stopGrace = 10 * time.Second

// loopGrace is how long Close waits for the loop that starts and checks the
// server, once the time it was given is over.
const loopGrace = 2 * time.Second

// Readiness is what the workload must pass to be ready.
type Readiness struct {
	// HTTPGet is a path that must answer 2xx.
	HTTPGet string
	// GRPC asks over gRPC what the protocol asks over HTTP by default; for a
	// protocol that defines no check, that the gRPC connection is there.
	GRPC bool
	// TCP asks only for a connection, in place of the check of the protocol.
	TCP bool
	// Models are names the workload must report as available.
	Models []string
	// Warmup is a request sent once per start of the workload.
	Warmup *Warmup

	Period           time.Duration
	Timeout          time.Duration
	FailureThreshold int
}

// Warmup is the request that shows the workload answers.
type Warmup struct {
	Path        string
	Method      string
	ContentType string
	Body        []byte
	Timeout     time.Duration
}

// Options configure the workload.
type Options struct {
	// HTTP and GRPC are where the server listens: workload.http and
	// workload.grpc of the configuration. At least one is required.
	HTTP string
	GRPC string
	// Command starts the server; empty for an external one.
	Command []string
	// Env is the whole environment of a managed server.
	Env []string
	// Restart restarts a managed server in place when it exits. Without it
	// the exit is reported with OnExit, for the gateway to exit too.
	Restart bool
	// InitTimeout bounds the first wait for the server to be ready; zero
	// means no bound.
	InitTimeout time.Duration
	Readiness   Readiness
	// Protocol is the interface the server is behind, one of the Protocol
	// constants.
	Protocol string
	Logger   *slog.Logger

	// OnGate is told each change of a gate.
	OnGate func(gate Gate, state State, detail string)
	// OnExit is called when a managed server that was ready exited and is
	// not restarted.
	OnExit func(exitCode int)
	// OnRestart is called each time a managed server is started again.
	OnRestart func()
	// OnRestartsExhausted is called when a managed server did not come back
	// to ready maxFailedRestarts times in a row.
	OnRestartsExhausted func()
}

// ExitError is the exit of a managed server before it was ever ready, when
// it is not restarted.
type ExitError struct {
	Code int
}

func (e *ExitError) Error() string {
	return fmt.Sprintf("the server exited with status %d before it was ready", e.Code)
}

// NotReadyError is the end of the time a server had to become ready.
type NotReadyError struct {
	After  time.Duration
	Detail string
}

func (e *NotReadyError) Error() string {
	return fmt.Sprintf("the server was not ready after %s: %s", e.After, e.Detail)
}

// Server is a server workload.
type Server struct {
	opts Options

	http      *endpoint // nil when the server has no HTTP
	grpc      *endpoint // nil when it has no gRPC
	plain     *http.Transport
	h2c       *http.Transport
	transport http.RoundTripper
	client    *http.Client
	conn      *grpc.ClientConn
	checks    []check
	// dial says whether an external server is there: connect, unless a test
	// puts something else in its place
	dial func(ctx context.Context) error

	firstReady chan struct{}
	startErr   chan error
	stop       chan struct{}
	stopOnce   sync.Once
	finished   chan struct{}

	mu      sync.Mutex
	ready   bool
	detail  string
	process *supervisor.Process
	started bool // Start was called
}

var (
	_ core.Workload     = (*Server)(nil)
	_ core.HTTPUpstream = (*Server)(nil)
	_ core.GRPCUpstream = (*Server)(nil)
)

// New returns a server workload that is not started.
func New(opts Options) (*Server, error) {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Readiness.Period <= 0 {
		opts.Readiness.Period = DefaultPeriod
	}
	if opts.Readiness.Timeout <= 0 {
		opts.Readiness.Timeout = DefaultCheckTimeout
	}
	if opts.Readiness.FailureThreshold <= 0 {
		opts.Readiness.FailureThreshold = DefaultFailureThreshold
	}
	s := &Server{
		opts:       opts,
		firstReady: make(chan struct{}),
		startErr:   make(chan error, 1),
		stop:       make(chan struct{}),
		finished:   make(chan struct{}),
	}
	if opts.HTTP == "" && opts.GRPC == "" {
		return nil, errors.New("a server workload needs workload.http, workload.grpc or both")
	}
	if opts.HTTP != "" {
		target, err := parseHTTP(opts.HTTP)
		if err != nil {
			return nil, err
		}
		s.http = &target
		dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, target.network, target.address)
		}
		// HTTP/1.1, as nearly every server speaks it. Nothing is added to a
		// request and nothing is taken from an answer: no Accept-Encoding of
		// the gateway's own, no decompression, no proxy of the environment.
		s.plain = &http.Transport{
			DialContext:           dial,
			DisableCompression:    true,
			MaxIdleConnsPerHost:   1024,
			IdleConnTimeout:       90 * time.Second,
			ExpectContinueTimeout: time.Second,
		}
		// gRPC needs HTTP/2, which a server without TLS takes with prior
		// knowledge.
		protocols := new(http.Protocols)
		protocols.SetUnencryptedHTTP2(true)
		s.h2c = &http.Transport{
			DialContext:        dial,
			DisableCompression: true,
			IdleConnTimeout:    90 * time.Second,
			Protocols:          protocols,
		}
		s.transport = byProtocol{plain: s.plain, h2c: s.h2c}
		s.client = &http.Client{
			Transport: s.plain,
			// a check asks one route: where it redirects to is not it
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	if opts.GRPC != "" {
		target, err := parseGRPC(opts.GRPC)
		if err != nil {
			return nil, err
		}
		s.grpc = &target
		// the address is dialled as it is written: no name resolution
		// service, no proxy, no service configuration from DNS
		name := "passthrough:///" + target.address
		if target.network == "unix" {
			name = "unix://" + target.address
		}
		// A server that is still loading refuses connections for a while.
		// With the defaults of gRPC the wait between two attempts grows to
		// two minutes, and the gateway would be that late in seeing the
		// server: it is kept near the period of the checks, which also
		// start an attempt at once when one fails.
		conn, err := grpc.NewClient(name,
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithNoProxy(),
			grpc.WithDisableServiceConfig(),
			grpc.WithConnectParams(grpc.ConnectParams{
				Backoff: backoff.Config{
					BaseDelay: 100 * time.Millisecond, Multiplier: 1.6, Jitter: 0.2,
					MaxDelay: min(max(opts.Readiness.Period, 200*time.Millisecond), 2*time.Second),
				},
				MinConnectTimeout: 5 * time.Second,
			}),
		)
		if err != nil {
			return nil, fmt.Errorf("workload.grpc: %w", err)
		}
		s.conn = conn
	}
	s.dial = s.connect
	var err error
	if s.checks, err = s.newChecks(); err != nil {
		s.closeConnections()
		return nil, err
	}
	if warmup := opts.Readiness.Warmup; warmup != nil && s.http == nil {
		s.closeConnections()
		return nil, errors.New("readiness.warmup sends an HTTP request: it needs workload.http")
	}
	return s, nil
}

// byProtocol sends gRPC requests over HTTP/2 and everything else over
// HTTP/1.1.
type byProtocol struct {
	plain, h2c http.RoundTripper
}

func (t byProtocol) RoundTrip(request *http.Request) (*http.Response, error) {
	if isGRPC(request.Header.Get("Content-Type")) {
		return t.h2c.RoundTrip(request)
	}
	return t.plain.RoundTrip(request)
}

// isGRPC reports whether a content type is gRPC over HTTP/2:
// application/grpc, with or without a message format, and not gRPC-Web,
// which is made for HTTP/1.1.
func isGRPC(contentType string) bool {
	rest, found := strings.CutPrefix(contentType, "application/grpc")
	return found && (rest == "" || rest[0] == '+' || rest[0] == ';')
}

// Managed reports whether the gateway starts the server.
func (s *Server) Managed() bool { return len(s.opts.Command) > 0 }

// Invoke implements core.Workload: a server takes no events.
func (s *Server) Invoke(context.Context, *core.Event) (*core.Response, error) {
	return nil, core.ErrUnsupported
}

// Transport implements core.HTTPUpstream. It is nil for a server without
// HTTP.
func (s *Server) Transport() http.RoundTripper {
	if s.transport == nil {
		return nil
	}
	return s.transport
}

// BaseURL implements core.HTTPUpstream.
func (s *Server) BaseURL() *url.URL {
	if s.http == nil {
		return nil
	}
	return s.http.base
}

// Conn implements core.GRPCUpstream. It is nil for a server without gRPC.
func (s *Server) Conn() *grpc.ClientConn { return s.conn }

// Ready implements core.Workload.
func (s *Server) Ready(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ready {
		return nil
	}
	return fmt.Errorf("%w: %s", core.ErrUpstream, s.detail)
}

// Start starts a managed server, then waits until the server has passed its
// readiness checks and answered the warm-up request, when there is one. It
// returns an *ExitError when a managed server that is not restarted exits
// first, and a *NotReadyError when InitTimeout passes.
func (s *Server) Start(ctx context.Context) error {
	s.mu.Lock()
	s.started = true
	s.mu.Unlock()
	go s.run()
	select {
	case <-s.firstReady:
		return nil
	case err := <-s.startErr:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close implements core.Workload: it stops the checks and a managed server,
// which has until ctx is done to exit before it is killed.
func (s *Server) Close(ctx context.Context) error {
	s.stopOnce.Do(func() { close(s.stop) })
	s.mu.Lock()
	started := s.started
	s.mu.Unlock()
	if started {
		// The loop ends as soon as it sees the stop. Should it not, the
		// gateway still stops in the time it has.
		select {
		case <-s.finished:
		case <-ctx.Done():
			// a time that is already over is no reason to leave behind a
			// server that the loop is starting just now
			select {
			case <-s.finished:
			case <-time.After(loopGrace):
				s.opts.Logger.Error("the checks of the server did not end in time")
			}
		}
	}
	// Read once the loop that starts the server has ended: a server it
	// started while this was called is stopped too.
	s.mu.Lock()
	process := s.process
	s.mu.Unlock()
	if process != nil {
		grace := stopGrace
		if deadline, bounded := ctx.Deadline(); bounded {
			grace = max(time.Until(deadline), 0)
		}
		process.Stop(grace)
	}
	s.closeConnections()
	return nil
}

func (s *Server) closeConnections() {
	if s.plain != nil {
		s.plain.CloseIdleConnections()
		s.h2c.CloseIdleConnections()
	}
	if s.conn != nil {
		s.conn.Close() // nolint: errcheck
	}
}

func (s *Server) gate(gate Gate, state State, detail string) {
	if s.opts.OnGate != nil {
		s.opts.OnGate(gate, state, detail)
	}
}

func (s *Server) setReady(ready bool, detail string) {
	s.mu.Lock()
	s.ready, s.detail = ready, detail
	s.mu.Unlock()
}

func (s *Server) stopping() bool {
	select {
	case <-s.stop:
		return true
	default:
		return false
	}
}

// run is the life of the workload: one turn of the loop for each time the
// server is started, by the gateway or, for an external server, once.
func (s *Server) run() {
	defer close(s.finished)
	var (
		restarts  supervisor.Backoff
		launched  bool // the server was started once
		everReady bool
		// until when the server has to be ready for the first time; zero
		// for no bound
		deadline time.Time
		expired  <-chan time.Time
		began    = time.Now()
	)
	if s.opts.InitTimeout > 0 {
		deadline = began.Add(s.opts.InitTimeout)
		timer := time.NewTimer(s.opts.InitTimeout)
		defer timer.Stop()
		expired = timer.C
	}
	failStart := func(err error) {
		select {
		case s.startErr <- err:
		default:
		}
	}
	notReady := func() {
		s.mu.Lock()
		detail := s.detail
		s.mu.Unlock()
		failStart(&NotReadyError{After: time.Since(began).Round(time.Millisecond), Detail: detail})
	}
	for {
		// asked to stop while the last server was going, or between two
		if s.stopping() {
			return
		}
		var process *supervisor.Process
		if s.Managed() {
			started, err := supervisor.Start(supervisor.Spec{Argv: s.opts.Command, Env: s.opts.Env})
			if err != nil {
				if !everReady && restarts.Failures() == 0 {
					// a command that cannot be run is a mistake in the
					// configuration: trying again does not help
					failStart(fmt.Errorf("starting the server: %w", err))
					return
				}
				s.setReady(false, "the server could not be started again: "+err.Error())
				s.opts.Logger.Error("the server could not be started again", "error", err.Error())
			} else {
				process = started
				s.mu.Lock()
				s.process = process
				s.mu.Unlock()
				if launched && s.opts.OnRestart != nil {
					s.opts.OnRestart()
				}
				launched = true
				s.gate(GateStarted, Passed, fmt.Sprintf("pid %d", process.Pid()))
			}
		}

		if !s.Managed() || process != nil {
			life := s.serve(process, &everReady, deadline)
			if everReady {
				// the time to become ready bounds the first wait alone
				expired = nil
			}
			switch life {
			case lifeStopped:
				return // Close stops the server
			case lifeExpired:
				notReady()
				return // and so it does here, when the gateway gives up
			case lifeServed:
				// a server that came back to ready is a restart that worked
				restarts.Reset()
			}
			if process == nil {
				return // an external server has no exit to act on
			}
			// What the server started and left behind goes with it: a
			// worker that outlives its parent still holds the port and the
			// memory that the next server needs.
			process.Stop(0)
			// and it is not there to stop any more: its number may be given
			// to another process
			s.mu.Lock()
			s.process = nil
			s.mu.Unlock()
			exitCode, _ := process.ExitCode()
			s.setReady(false, fmt.Sprintf("the server exited with status %d", exitCode))
			s.opts.Logger.Error("the server exited", "exit_code", exitCode, "was_ready", life == lifeServed)
			if !s.opts.Restart {
				if everReady {
					if s.opts.OnExit != nil {
						s.opts.OnExit(exitCode)
					}
				} else {
					failStart(&ExitError{Code: exitCode})
				}
				return
			}
			state := s.unready(everReady)
			detail := fmt.Sprintf("the server exited with status %d and is started again", exitCode)
			s.gate(GateStarted, state, detail)
			s.gate(GateInitialized, state, detail)
			if s.opts.Readiness.Warmup != nil {
				s.gate(GateWarm, state, "")
			}
		}

		delay := restarts.Next()
		if restarts.Failures() > maxFailedRestarts && s.opts.OnRestartsExhausted != nil {
			s.opts.OnRestartsExhausted()
		}
		wait := time.NewTimer(delay)
		for waiting := true; waiting; {
			select {
			case <-s.stop:
				wait.Stop()
				return
			case <-expired:
				// the time to become ready passed between two starts
				if !everReady {
					wait.Stop()
					notReady()
					return
				}
				expired = nil
			case <-wait.C:
				waiting = false
			}
		}
	}
}

// How a life of the server ended.
type life int

const (
	// lifeStopped: the gateway is stopping.
	lifeStopped life = iota
	// lifeExpired: the server was not ready in the time it had.
	lifeExpired
	// lifeFailed: a managed server exited before it was ready.
	lifeFailed
	// lifeServed: a managed server exited after it had been ready.
	lifeServed
)

// serve checks the server until it exits, for a managed one, or until the
// gateway stops. Until the server was ready for the first time, deadline
// bounds everything that is asked of it, the warm-up request included.
func (s *Server) serve(process *supervisor.Process, everReady *bool, deadline time.Time) life {
	// the context of everything asked of this life of the server
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var exited <-chan struct{}
	if process != nil {
		exited = process.Done()
	}
	go func() {
		select {
		case <-s.stop:
		case <-exited:
		case <-ctx.Done():
		}
		cancel()
	}()
	// the same, bounded by the time the server has to become ready
	starting, expired := ctx, (<-chan struct{})(nil)
	if !*everReady && !deadline.IsZero() {
		var release context.CancelFunc
		starting, release = context.WithDeadline(ctx, deadline)
		defer release()
		expired = starting.Done()
	}
	// asking is what a check or the warm-up request runs under
	asking := func() context.Context {
		if *everReady {
			return ctx
		}
		return starting
	}

	var (
		readiness   = s.opts.Readiness
		connected   = process != nil // an external server is connected to first
		initialized bool             // the checks passed in this life
		warm        = readiness.Warmup == nil
		served      bool // ready at least once in this life
		failures    int  // checks that failed in a row
		unreachable int  // connections that failed in a row
		tick        = time.NewTimer(0)
	)
	defer tick.Stop()
	if !connected {
		s.gate(GateStarted, s.unready(*everReady), "connecting to "+s.dialled().String())
	}
	if !warm {
		s.gate(GateWarm, s.unready(*everReady), "")
	}
	// end says why this life is over, once something of it was cancelled
	end := func() life {
		gone := false
		select {
		case <-exited:
			gone = true
		default:
		}
		switch {
		case s.stopping():
			return lifeStopped
		case gone && served:
			return lifeServed
		case gone:
			return lifeFailed
		default:
			return lifeExpired
		}
	}
	for {
		select {
		case <-s.stop:
			return lifeStopped
		case <-exited:
			return end()
		case <-expired:
			if !*everReady {
				return end()
			}
			expired = nil
			continue
		case <-tick.C:
		}
		// whichever of them the select took, a deadline that passed ends the wait
		if asking().Err() != nil {
			return end()
		}
		tick.Reset(readiness.Period)
		// an attempt to connect now, in place of one that gRPC put off
		if s.conn != nil && s.conn.GetState() == connectivity.TransientFailure {
			s.conn.ResetConnectBackoff()
		}

		// an external server: is anything listening at all
		if process == nil {
			err := s.dial(asking())
			if asking().Err() != nil {
				return end()
			}
			if err != nil {
				unreachable++
			} else {
				unreachable = 0
			}
			switch {
			case err != nil && connected && (refused(err) || unreachable >= readiness.FailureThreshold):
				// It went away: its container restarts, and what it had
				// loaded is gone with it. A connection that is refused says
				// so at once; one that only takes too long, as with a
				// server under load, says so when it goes on.
				connected, initialized, warm = false, false, readiness.Warmup == nil
				failures = 0
				detail := "the connection to " + s.dialled().String() + " was lost: " + err.Error()
				s.setReady(false, detail)
				s.gate(GateStarted, s.unready(*everReady), detail)
				s.gate(GateInitialized, s.unready(*everReady), detail)
				if !warm {
					s.gate(GateWarm, s.unready(*everReady), "")
				}
				continue
			case err != nil && connected:
				continue // not yet taken for gone
			case err != nil:
				detail := "connecting to " + s.dialled().String() + ": " + err.Error()
				s.setReady(false, detail)
				s.gate(GateStarted, s.unready(*everReady), detail)
				continue
			case !connected:
				connected = true
				s.gate(GateStarted, Passed, "connected to "+s.dialled().String())
				if s.conn != nil {
					s.conn.ResetConnectBackoff()
				}
			}
		}

		detail := s.check(asking())
		if asking().Err() != nil {
			return end()
		}
		if detail != "" {
			switch {
			case !initialized:
				s.setReady(false, detail)
				s.gate(GateInitialized, s.unready(*everReady), detail)
			default:
				failures++
				if failures >= readiness.FailureThreshold {
					s.setReady(false, detail)
					s.gate(GateInitialized, Failed, detail)
				}
			}
			continue
		}
		failures = 0
		initialized = true
		s.gate(GateInitialized, Passed, "")

		if !warm {
			detail := s.warmup(asking())
			if asking().Err() != nil {
				how := end()
				if how == lifeExpired {
					// what it was waiting for, for the error that says so
					s.setReady(false, "the warm-up request was not answered in time")
				}
				return how
			}
			if detail != "" {
				s.setReady(false, detail)
				s.gate(GateWarm, s.unready(*everReady), detail)
				continue
			}
			warm = true
			s.gate(GateWarm, Passed, "")
		}
		s.setReady(true, "")
		served = true
		if !*everReady {
			*everReady = true
			expired = nil
			close(s.firstReady)
		}
	}
}

// refused reports whether a connection failed because nothing listens: the
// port is closed, or the socket is not there.
func refused(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOENT)
}

// unready is the state of a gate that does not pass: pending while the
// gateway starts, failed once it had been ready.
func (s *Server) unready(everReady bool) State {
	if everReady {
		return Failed
	}
	return Pending
}
