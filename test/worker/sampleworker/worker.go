// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package sampleworker is a worker of the worker protocol
// (docs/spec/worker-protocol.md) written from that document alone, with the
// standard library: the second implementation next to dhserverless, and an
// example for whoever writes a third. It serves the conformance function of
// test/worker/README.md and nothing else.
//
// It runs in the two modes of the protocol: started by the gateway, on the
// connection it finds as a file descriptor, or listening on an address the
// gateway connects to.
package sampleworker

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	protocolVersion = 1
	maxHeaderSize   = 1 << 20
	defaultMaxFrame = 64 << 20
)

// Options say how the worker runs.
type Options struct {
	// FD is the file descriptor of the connection to a gateway that started
	// the worker. It is used when Listen is empty.
	FD int
	// Listen is unix:///path or tcp://host:port: the worker waits there for
	// the gateway, and for the next one when a connection ends.
	Listen string
	// Concurrency is how many events the worker takes at the same time.
	Concurrency int
	// InitDelay is how long the worker takes to become ready, and InitFails
	// makes it fail to: what a model that loads, or does not, looks like.
	InitDelay time.Duration
	InitFails bool
	// Version is the protocol version the worker says it speaks, when not
	// the one it does.
	Version int
	// HelloTimeout is how long a worker that listens waits for the hello of
	// what connected. Default five seconds.
	HelloTimeout time.Duration
}

// header is the header of a frame: the members the worker reads and writes.
type header struct {
	T           string            `json:"t"`
	V           int               `json:"v,omitempty"`
	ID          string            `json:"id,omitempty"`
	WorkerID    *int              `json:"worker_id,omitempty"`
	MaxFrame    int               `json:"max_frame,omitempty"`
	Kind        string            `json:"kind,omitempty"`
	Name        string            `json:"name,omitempty"`
	Method      string            `json:"method,omitempty"`
	Path        string            `json:"path,omitempty"`
	URL         string            `json:"url,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Fields      map[string]any    `json:"fields,omitempty"`
	ContentType string            `json:"content_type,omitempty"`
	TS          json.Number       `json:"ts,omitempty"`
	Traceparent string            `json:"traceparent,omitempty"`
	HasBody     *bool             `json:"has_body,omitempty"`
	PID         int               `json:"pid,omitempty"`
	Concurrency int               `json:"concurrency,omitempty"`
	Stage       string            `json:"stage,omitempty"`
	Status      int               `json:"status,omitempty"`
	Message     string            `json:"message,omitempty"`
	Traceback   string            `json:"traceback,omitempty"`
}

var errFrame = errors.New("invalid frame")

func readFrame(r io.Reader, maxFrame int) (*header, []byte, error) {
	var prefix [8]byte
	if _, err := io.ReadFull(r, prefix[:]); err != nil {
		return nil, nil, err
	}
	headerLength := int(binary.BigEndian.Uint32(prefix[0:4]))
	bodyLength := int(binary.BigEndian.Uint32(prefix[4:8]))
	if headerLength == 0 || headerLength > maxHeaderSize || headerLength+bodyLength > maxFrame {
		return nil, nil, fmt.Errorf("%w: a header of %d bytes and a body of %d", errFrame, headerLength, bodyLength)
	}
	raw := make([]byte, headerLength)
	if _, err := io.ReadFull(r, raw); err != nil {
		return nil, nil, err
	}
	body := make([]byte, bodyLength)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, nil, err
	}
	decoded := &header{}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	// members the worker does not know are ignored: json does that
	if err := decoder.Decode(decoded); err != nil || decoded.T == "" {
		return nil, nil, fmt.Errorf("%w: the header is not an object with a type", errFrame)
	}
	return decoded, body, nil
}

// session is one connection to a gateway.
type session struct {
	conn     net.Conn
	writing  sync.Mutex
	maxFrame int
	workerID int
	// cancels of the events in flight, by id
	mu      sync.Mutex
	cancels map[string]context.CancelFunc
}

func (s *session) send(frame header, body []byte) error {
	encoded, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	prefix := make([]byte, 8, 8+len(encoded)+len(body))
	binary.BigEndian.PutUint32(prefix[0:4], uint32(len(encoded)))
	binary.BigEndian.PutUint32(prefix[4:8], uint32(len(body)))
	s.writing.Lock()
	defer s.writing.Unlock()
	_, err = s.conn.Write(append(append(prefix, encoded...), body...))
	return err
}

// worker is what lasts through the connections of a worker that listens.
type worker struct {
	opts        Options
	initialised bool
}

// how a connection ended
type outcome int

const (
	gone    outcome = iota // the gateway closed the connection
	stopped                // the gateway asked the worker to stop
	broken                 // a frame that breaks the protocol
	failed                 // the worker could not initialise
)

// Run runs the worker and returns its exit status: 0 after a stop or the end
// of the connection, 1 after a frame that breaks the protocol, 2 when the
// worker could not initialise.
func Run(opts Options) int {
	if opts.Concurrency < 1 {
		opts.Concurrency = 1
	}
	if opts.HelloTimeout <= 0 {
		opts.HelloTimeout = 5 * time.Second
	}
	w := &worker{opts: opts}
	if opts.Listen == "" {
		conn, err := net.FileConn(os.NewFile(uintptr(opts.FD), "gateway"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "sampleworker: no connection to the gateway:", err)
			return 1
		}
		switch w.serve(conn) {
		case broken:
			return 1
		case failed:
			return 2
		}
		return 0
	}

	network, address, found := strings.Cut(opts.Listen, "://")
	if !found || (network != "unix" && network != "tcp") {
		fmt.Fprintln(os.Stderr, "sampleworker: an address is unix:///path or tcp://host:port:", opts.Listen)
		return 1
	}
	if network == "unix" {
		os.Remove(address) // nolint: errcheck
	}
	listener, err := net.Listen(network, address)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sampleworker:", err)
		return 1
	}
	defer listener.Close()
	for {
		conn, err := listener.Accept()
		if err != nil {
			return 0
		}
		// One gateway at a time. The end of a connection is not the end of
		// the worker: the gateway may be the one that restarted.
		switch w.serve(conn) {
		case stopped:
			return 0
		case failed:
			return 2
		}
	}
}

// serve serves one connection to its end.
func (w *worker) serve(conn net.Conn) outcome {
	defer conn.Close()
	s := &session{conn: conn, maxFrame: defaultMaxFrame, cancels: map[string]context.CancelFunc{}}
	reader := bufio.NewReaderSize(conn, 64<<10)

	// 1. The gateway says hello first. A worker that listens serves one
	// connection at a time: what connected and says nothing is not waited
	// for, or the gateway would wait behind it.
	if w.opts.Listen != "" {
		conn.SetReadDeadline(time.Now().Add(w.opts.HelloTimeout)) // nolint: errcheck
	}
	hello, _, err := readFrame(reader, defaultMaxFrame)
	if err != nil {
		return broken
	}
	conn.SetReadDeadline(time.Time{}) // nolint: errcheck
	if hello.T != "hello" || hello.V != protocolVersion {
		s.send(header{T: "fatal", Message: fmt.Sprintf("unsupported protocol version %d", hello.V)}, nil) // nolint: errcheck
		return broken
	}
	if hello.WorkerID != nil {
		s.workerID = *hello.WorkerID
	}
	if hello.MaxFrame > maxHeaderSize {
		s.maxFrame = hello.MaxFrame
	}

	// 2. the worker initialises, once, and says that it is ready
	if !w.initialised {
		s.send(header{T: "status", Stage: "loading"}, nil) // nolint: errcheck
		time.Sleep(w.opts.InitDelay)
		if w.opts.InitFails {
			s.send(header{T: "fatal", Message: "the sample worker was told to fail", Traceback: "sampleworker.serve"}, nil) // nolint: errcheck
			return failed
		}
		w.initialised = true
	}
	version := protocolVersion
	if w.opts.Version != 0 {
		version = w.opts.Version
	}
	if err := s.send(header{T: "ready", V: version, PID: os.Getpid(), Concurrency: w.opts.Concurrency}, nil); err != nil {
		return gone
	}

	// 3. events, each answered by exactly one response, stream or error
	var inFlight sync.WaitGroup
	end := func(how outcome) outcome {
		if how == stopped {
			inFlight.Wait() // what is in flight is finished
			return how
		}
		// nobody is left to answer
		s.mu.Lock()
		for _, cancel := range s.cancels {
			cancel()
		}
		s.mu.Unlock()
		inFlight.Wait()
		return how
	}
	for {
		frame, body, err := readFrame(reader, s.maxFrame)
		switch {
		case errors.Is(err, errFrame):
			return end(broken)
		case err != nil:
			return end(gone) // the end of the stream: the same as stop
		}
		switch frame.T {
		case "event":
			ctx, cancel := context.WithCancel(context.Background())
			s.mu.Lock()
			s.cancels[frame.ID] = cancel
			s.mu.Unlock()
			inFlight.Add(1)
			handle := func() {
				defer inFlight.Done()
				s.handle(ctx, frame, body)
				s.mu.Lock()
				delete(s.cancels, frame.ID)
				s.mu.Unlock()
				cancel()
			}
			if w.opts.Concurrency > 1 {
				go handle()
			} else {
				handle()
			}
		case "cancel":
			s.mu.Lock()
			if cancel := s.cancels[frame.ID]; cancel != nil {
				cancel()
			}
			s.mu.Unlock()
		case "stop":
			return end(stopped)
		}
		// drain needs nothing: no event follows it. Types the worker does
		// not know are ignored.
	}
}

func number(fields map[string]any, name string) int {
	switch value := fields[name].(type) {
	case json.Number:
		parsed, _ := value.Int64()
		return int(parsed)
	case string:
		parsed, _ := strconv.Atoi(value)
		return parsed
	}
	return 0
}

// handle answers one event with the conformance function: what it does is
// chosen by the path.
func (s *session) handle(ctx context.Context, event *header, body []byte) {
	limit := s.maxFrame - maxHeaderSize
	respond := func(status int, contentType string, headers map[string]string, payload []byte) {
		if len(payload) > limit {
			// a frame over the limit would cost the connection, and with it
			// every event in flight
			s.send(header{T: "error", ID: event.ID, Message: fmt.Sprintf("an answer of %d bytes does not fit a frame: at most %d bytes", len(payload), limit)}, nil) // nolint: errcheck
			return
		}
		s.send(header{T: "response", ID: event.ID, Status: status, ContentType: contentType, Headers: headers}, payload) // nolint: errcheck
	}
	switch event.Path {
	case "/echo":
		contentType := event.ContentType
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		respond(200, contentType, map[string]string{"X-Conformance": "echo"}, body)
	case "/status":
		code := number(event.Fields, "code")
		respond(code, "text/plain", map[string]string{"X-Code": strconv.Itoa(code)}, []byte("status"))
	case "/stream":
		count := number(event.Fields, "count")
		head := header{T: "chunk", ID: event.ID, Status: 200, ContentType: "text/plain", Headers: map[string]string{"X-Conformance": "stream"}}
		if count == 0 {
			s.send(head, nil) // nolint: errcheck
		}
		for index := range count {
			s.send(head, fmt.Appendf(nil, "chunk-%d\n", index)) // nolint: errcheck
			head = header{T: "chunk", ID: event.ID}
		}
		s.send(header{T: "end", ID: event.ID}, nil) // nolint: errcheck
	case "/fail":
		s.send(header{T: "error", ID: event.ID, Message: "conformance failure", Traceback: "sampleworker.handle"}, nil) // nolint: errcheck
	case "/sleep":
		select {
		case <-time.After(time.Duration(number(event.Fields, "ms")) * time.Millisecond):
			respond(200, "text/plain", nil, []byte("slept"))
		case <-ctx.Done():
			// cancelled: the event still gets its last frame
			s.send(header{T: "error", ID: event.ID, Message: "cancelled"}, nil) // nolint: errcheck
		}
	case "/big":
		respond(200, "text/plain", nil, []byte(strings.Repeat("x", number(event.Fields, "n"))))
	default:
		// what the worker was given, as it understood it
		hasBody := event.HasBody == nil || *event.HasBody
		described, _ := json.Marshal(map[string]any{
			"id": event.ID, "kind": event.Kind, "name": event.Name, "method": event.Method, "path": event.Path, "url": event.URL,
			"headers": orEmpty(event.Headers), "fields": orEmptyFields(event.Fields), "content_type": event.ContentType,
			"ts": event.TS, "trace_id": traceID(event.Traceparent), "has_body": hasBody,
			"body_length": len(body), "worker_id": s.workerID,
		})
		respond(200, "application/json", nil, described)
	}
}

// traceID is the trace of a W3C trace context, or empty.
func traceID(traceparent string) string {
	parts := strings.Split(traceparent, "-")
	if len(parts) == 4 && len(parts[1]) == 32 {
		return parts[1]
	}
	return ""
}

func orEmpty(values map[string]string) map[string]string {
	if values == nil {
		return map[string]string{}
	}
	return values
}

func orEmptyFields(values map[string]any) map[string]any {
	if values == nil {
		return map[string]any{}
	}
	return values
}

// FromEnvironment reads the options of a worker from the environment, for a
// test binary that runs as the worker when it is started with them:
//
//	DH_SAMPLE_WORKER              "fd" for the connection on file descriptor 3,
//	                              or the address to listen on
//	DH_SAMPLE_WORKER_CONCURRENCY  events at the same time; default 1
//	DH_SAMPLE_WORKER_INIT_DELAY   how long it takes to become ready, as "300ms"
//	DH_SAMPLE_WORKER_INIT_FAILS   set: it fails to initialise
//	DH_SAMPLE_WORKER_VERSION      the protocol version it says it speaks
//	DH_SAMPLE_WORKER_HELLO        how long it waits for a hello, as "1s"
//
// It reports false when DH_SAMPLE_WORKER is not set.
func FromEnvironment() (Options, bool) {
	mode := os.Getenv("DH_SAMPLE_WORKER")
	if mode == "" {
		return Options{}, false
	}
	opts := Options{FD: 3}
	if mode != "fd" {
		opts.Listen = mode
	}
	opts.Concurrency, _ = strconv.Atoi(os.Getenv("DH_SAMPLE_WORKER_CONCURRENCY"))
	opts.InitDelay, _ = time.ParseDuration(os.Getenv("DH_SAMPLE_WORKER_INIT_DELAY"))
	opts.InitFails = os.Getenv("DH_SAMPLE_WORKER_INIT_FAILS") != ""
	opts.Version, _ = strconv.Atoi(os.Getenv("DH_SAMPLE_WORKER_VERSION"))
	opts.HelloTimeout, _ = time.ParseDuration(os.Getenv("DH_SAMPLE_WORKER_HELLO"))
	return opts, true
}
