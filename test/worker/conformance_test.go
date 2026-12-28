// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package worker_test is the conformance suite of the worker protocol
// (docs/spec/worker-protocol.md). It does what the gateway does, frame by
// frame, to a worker that runs the conformance function of README.md, and
// checks the answers against the specification. It shares no code with the
// gateway: its codec is its own.
//
// By default it runs against the reference worker (dhserverless, in Python)
// and against the sample worker in Go of this directory, each started as the
// gateway starts one and each listening for the gateway. Another worker is
// tested with DH_WORKER_COMMAND or DH_WORKER_ADDRESS: see README.md.
package worker_test

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/scc-digitalhub/digitalhub-serverless/test/harness"
	"github.com/scc-digitalhub/digitalhub-serverless/test/worker/sampleworker"
)

// The test binary is also the sample worker.
func TestMain(m *testing.M) {
	if opts, is := sampleworker.FromEnvironment(); is {
		os.Exit(sampleworker.Run(opts))
	}
	os.Exit(m.Run())
}

const (
	maxHeader = 1 << 20
	// patience is how long the suite waits for a frame it expects.
	patience = 20 * time.Second
)

// target is a worker under test: a command that the suite starts as the
// gateway does, with the connection as file descriptor 3, or an address
// where a worker listens.
type target struct {
	name    string
	command []string
	env     []string
	// address of a worker that listens; listen starts it when the suite
	// does, and is nil for one that somebody else runs
	address string
	listen  func(t *testing.T) *exec.Cmd
}

func (tg target) managed() bool { return tg.address == "" }

// header is the header of a frame.
type header map[string]any

func (h header) text(name string) string {
	value, _ := h[name].(string)
	return value
}

func (h header) number(name string) int {
	value, _ := h[name].(float64)
	return int(value)
}

// session is one connection to the worker, with the gateway's side of it.
type session struct {
	t      *testing.T
	conn   net.Conn
	reader *bufio.Reader
	// of a worker the suite started for this connection
	process *exec.Cmd
	exited  chan struct{}
}

func encode(frame header, body []byte) []byte {
	encoded, _ := json.Marshal(frame)
	prefix := make([]byte, 8)
	binary.BigEndian.PutUint32(prefix[0:4], uint32(len(encoded)))
	binary.BigEndian.PutUint32(prefix[4:8], uint32(len(body)))
	return append(append(prefix, encoded...), body...)
}

func (s *session) send(frame header, body []byte) {
	s.t.Helper()
	s.raw(encode(frame, body))
}

func (s *session) raw(data []byte) {
	s.t.Helper()
	s.conn.SetWriteDeadline(time.Now().Add(patience)) // nolint: errcheck
	if _, err := s.conn.Write(data); err != nil {
		s.t.Fatalf("Writing to the worker: %v", err)
	}
}

// read returns the next frame of the worker, or the error that ended the
// connection.
func (s *session) read() (header, []byte, error) {
	s.conn.SetReadDeadline(time.Now().Add(patience)) // nolint: errcheck
	var prefix [8]byte
	if _, err := io.ReadFull(s.reader, prefix[:]); err != nil {
		return nil, nil, err
	}
	headerLength, bodyLength := binary.BigEndian.Uint32(prefix[0:4]), binary.BigEndian.Uint32(prefix[4:8])
	if headerLength == 0 || headerLength > maxHeader {
		return nil, nil, fmt.Errorf("the worker sent a header of %d bytes", headerLength)
	}
	raw := make([]byte, headerLength)
	if _, err := io.ReadFull(s.reader, raw); err != nil {
		return nil, nil, err
	}
	body := make([]byte, bodyLength)
	if _, err := io.ReadFull(s.reader, body); err != nil {
		return nil, nil, err
	}
	frame := header{}
	if err := json.Unmarshal(raw, &frame); err != nil {
		return nil, nil, fmt.Errorf("the worker sent a header that is not a JSON object: %q", raw)
	}
	if frame.text("t") == "" {
		return nil, nil, fmt.Errorf("the worker sent a frame without a type: %q", raw)
	}
	return frame, body, nil
}

func (s *session) receive() (header, []byte) {
	s.t.Helper()
	frame, body, err := s.read()
	if err != nil {
		s.t.Fatalf("Waiting for a frame of the worker: %v", err)
	}
	return frame, body
}

// ready reads the frames of the worker up to ready, and returns it with the
// stages the worker reported on the way (section 3 of the specification).
func (s *session) ready() (header, []string) {
	s.t.Helper()
	var stages []string
	for {
		frame, body := s.receive()
		switch frame.text("t") {
		case "status":
			stages = append(stages, frame.text("stage"))
		case "ready":
			if len(body) != 0 {
				s.t.Errorf("ready carries a body of %d bytes", len(body))
			}
			return frame, stages
		default:
			s.t.Fatalf("Before ready the worker sent %v", frame)
		}
	}
}

// event sends an event with the members of the specification; changes are
// set over them.
func (s *session) event(id, path string, body []byte, changes header) {
	s.t.Helper()
	frame := header{
		"t": "event", "id": id, "kind": "http", "name": "conformance", "method": "POST", "path": path, "url": path,
		"headers": map[string]string{}, "fields": map[string]any{}, "content_type": "", "ts": 1767225600000, "has_body": body != nil,
	}
	for name, value := range changes {
		frame[name] = value
	}
	s.send(frame, body)
}

// answer is what a worker sent for one event.
type answer struct {
	kind   string // response, stream or error
	head   header // of the response, of the first chunk, or of the error
	body   []byte // of the response, or of the chunks together
	chunks [][]byte
}

// answers reads frames until each of the events has its last one, and
// returns the answers by id with the order in which they were completed. A
// frame for another id, or a second answer for one, fails the test.
func (s *session) answers(ids ...string) (map[string]*answer, []string) {
	s.t.Helper()
	open := map[string]*answer{}
	for _, id := range ids {
		open[id] = nil
	}
	done := map[string]*answer{}
	var order []string
	for len(done) < len(ids) {
		frame, body := s.receive()
		id := frame.text("id")
		current, expected := open[id]
		if _, finished := done[id]; finished || !expected {
			s.t.Fatalf("A frame for an event that is not in flight: %v", frame)
		}
		switch frame.text("t") {
		case "response":
			if current != nil {
				s.t.Fatalf("A response after chunks, for event %q", id)
			}
			done[id] = &answer{kind: "response", head: frame, body: body}
		case "chunk":
			if current == nil {
				current = &answer{kind: "stream", head: frame}
				open[id] = current
			}
			current.chunks = append(current.chunks, body)
			current.body = append(current.body, body...)
			continue
		case "end":
			if current == nil {
				s.t.Fatalf("An end without a chunk, for event %q", id)
			}
			done[id] = current
		case "error":
			done[id] = &answer{kind: "error", head: frame}
			if current != nil {
				done[id].chunks = current.chunks // an error that aborts a stream
			}
		default:
			s.t.Fatalf("An unexpected frame: %v", frame)
		}
		order = append(order, id)
	}
	return done, order
}

func (s *session) answer(id string) *answer {
	s.t.Helper()
	all, _ := s.answers(id)
	return all[id]
}

// call sends an event and returns its answer.
func (s *session) call(id, path string, body []byte, changes header) *answer {
	s.t.Helper()
	s.event(id, path, body, changes)
	return s.answer(id)
}

// status and contentType of an answer, with the defaults of the protocol.
func (a *answer) status() int {
	if _, has := a.head["status"]; !has {
		return 200
	}
	return a.head.number("status")
}

func (a *answer) contentType() string {
	if contentType := a.head.text("content_type"); contentType != "" {
		return contentType
	}
	return "text/plain"
}

func (a *answer) header(name string) string {
	headers, _ := a.head["headers"].(map[string]any)
	value, _ := headers[name].(string)
	return value
}

func (a *answer) described(t *testing.T) header {
	t.Helper()
	if a.kind != "response" || a.contentType() != "application/json" {
		t.Fatalf("Not a description of the event: %s %v %q", a.kind, a.head, a.body)
	}
	seen := header{}
	if err := json.Unmarshal(a.body, &seen); err != nil {
		t.Fatalf("Not a description of the event: %q", a.body)
	}
	return seen
}

// exit waits for a worker the suite started to exit, and returns its status.
func (s *session) exit() int {
	s.t.Helper()
	select {
	case <-s.exited:
		return s.process.ProcessState.ExitCode()
	case <-time.After(patience):
		s.t.Fatal("The worker did not exit")
		return -1
	}
}

// closed reports whether the worker closed the connection, within a while.
func (s *session) closed() bool {
	for {
		_, _, err := s.read()
		if err == nil {
			continue
		}
		var timeout net.Error
		return !(errors.As(err, &timeout) && timeout.Timeout())
	}
}

// open connects to the worker without a word: for a managed one, it starts
// the process with one end of a socket pair as its file descriptor 3.
func (tg target) open(t *testing.T) *session {
	t.Helper()
	s := &session{t: t}
	if !tg.managed() {
		network, address, _ := strings.Cut(tg.address, "://")
		deadline := time.Now().Add(patience)
		for {
			conn, err := net.DialTimeout(network, address, time.Second)
			if err == nil {
				s.conn = conn
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("No worker listens at %s: %v", tg.address, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	} else {
		pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
		if err != nil {
			t.Fatal(err)
		}
		syscall.CloseOnExec(pair[0])
		ours, theirs := os.NewFile(uintptr(pair[0]), "gateway"), os.NewFile(uintptr(pair[1]), "worker")
		s.conn, err = net.FileConn(ours)
		ours.Close()
		if err != nil {
			t.Fatal(err)
		}
		s.process = exec.Command(tg.command[0], tg.command[1:]...)
		s.process.Env = append(os.Environ(), tg.env...)
		s.process.ExtraFiles = []*os.File{theirs}
		// what the worker logs is not part of the protocol
		s.process.Stdout, s.process.Stderr = io.Discard, io.Discard
		if os.Getenv("DH_WORKER_OUTPUT") != "" {
			s.process.Stdout, s.process.Stderr = os.Stderr, os.Stderr
		}
		if err := s.process.Start(); err != nil {
			t.Fatalf("Starting %v: %v", tg.command, err)
		}
		theirs.Close()
		s.exited = make(chan struct{})
		go func() {
			s.process.Wait() // nolint: errcheck
			close(s.exited)
		}()
	}
	s.reader = bufio.NewReaderSize(s.conn, 64<<10)
	t.Cleanup(func() {
		s.conn.Close()
		if s.process != nil {
			select {
			case <-s.exited:
			case <-time.After(5 * time.Second):
				s.process.Process.Kill() // nolint: errcheck
				<-s.exited
			}
		}
	})
	return s
}

// connect opens a connection, says hello and waits for ready.
func (tg target) connect(t *testing.T, hello header) (*session, header) {
	t.Helper()
	s := tg.open(t)
	frame := header{"t": "hello", "v": 1, "worker_id": 0}
	for name, value := range hello {
		frame[name] = value
	}
	s.send(frame, nil)
	ready, _ := s.ready()
	return s, ready
}

func repoRoot(t *testing.T) string {
	t.Helper()
	return harness.RepoRoot()
}

// shortSocket returns the address of a Unix socket with a short path.
func shortSocket(t *testing.T) string {
	t.Helper()
	directory, err := os.MkdirTemp("/tmp", "dhc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	return "unix://" + filepath.Join(directory, "w.sock")
}

func freeTCP(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return "tcp://" + listener.Addr().String()
}

// targets returns the workers to test: the one the environment names, or the
// two implementations of this repository in the two modes of the protocol.
func targets(t *testing.T) []target {
	t.Helper()
	if text := os.Getenv("DH_WORKER_COMMAND"); text != "" {
		var command []string
		if err := json.Unmarshal([]byte(text), &command); err != nil || len(command) == 0 {
			t.Fatalf(`DH_WORKER_COMMAND must be a JSON array of strings, as ["/app/worker", "--flag"]: %v`, err)
		}
		return []target{{name: "command", command: command}}
	}
	if address := os.Getenv("DH_WORKER_ADDRESS"); address != "" {
		return []target{{name: "address", address: address}}
	}

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// a worker that listens is started once, and serves every check on a
	// connection of its own: one gateway after another
	listening := func(address string, command []string, env ...string) func(t *testing.T) *exec.Cmd {
		return func(t *testing.T) *exec.Cmd {
			process := exec.Command(command[0], command[1:]...)
			process.Env = append(os.Environ(), env...)
			if os.Getenv("DH_WORKER_OUTPUT") != "" {
				process.Stdout, process.Stderr = os.Stderr, os.Stderr
			}
			if err := process.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				process.Process.Kill() // nolint: errcheck
				process.Wait()         // nolint: errcheck
			})
			return process
		}
	}
	sampleSocket, sampleTCP := shortSocket(t), freeTCP(t)
	all := []target{
		{name: "sample", command: []string{executable}, env: []string{"DH_SAMPLE_WORKER=fd"}},
		{name: "sample-concurrent", command: []string{executable}, env: []string{"DH_SAMPLE_WORKER=fd", "DH_SAMPLE_WORKER_CONCURRENCY=4"}},
		// the workers that listen are given a second to wait for a hello, for
		// the suite not to wait the five of their default
		{name: "sample-listening", address: sampleSocket,
			listen: listening(sampleSocket, []string{executable}, "DH_SAMPLE_WORKER="+sampleSocket, "DH_SAMPLE_WORKER_HELLO=1s")},
		{name: "sample-listening-concurrent", address: sampleTCP,
			listen: listening(sampleTCP, []string{executable}, "DH_SAMPLE_WORKER="+sampleTCP, "DH_SAMPLE_WORKER_CONCURRENCY=4", "DH_SAMPLE_WORKER_HELLO=1s")},
	}
	python, err := harness.ResolvePython()
	if err != nil {
		t.Logf("The reference worker is not tested: %v", err)
		return all
	}
	root := repoRoot(t)
	env := "PYTHONPATH=" + filepath.Join(root, "py") + string(os.PathListSeparator) + filepath.Join(root, "test", "worker")
	reference := func(arguments ...string) []string {
		return append([]string{python, "-u", "-m", "dhserverless.worker", "--handler", "conformance:handler"}, arguments...)
	}
	pythonSocket, pythonTCP := shortSocket(t), freeTCP(t)
	preloadSocket, preloadConcurrent := shortSocket(t), shortSocket(t)
	return append(all,
		target{name: "python", command: reference("--fd", "3"), env: []string{env}},
		target{name: "python-concurrent", command: reference("--fd", "3", "--concurrency", "4"), env: []string{env}},
		target{name: "python-listening", address: pythonSocket,
			listen: listening(pythonSocket, reference("--listen", pythonSocket, "--hello-timeout", "1"), env)},
		target{name: "python-listening-concurrent", address: pythonTCP,
			listen: listening(pythonTCP, reference("--listen", pythonTCP, "--concurrency", "4", "--hello-timeout", "1"), env)},
		// the process that loads the function once and forks a worker for
		// each connection: to the gateway, a worker that listens
		target{name: "python-preloaded", address: preloadSocket,
			listen: listening(preloadSocket, reference("--preload", "--listen", preloadSocket, "--hello-timeout", "1"), env)},
		target{name: "python-preloaded-concurrent", address: preloadConcurrent,
			listen: listening(preloadConcurrent, reference("--preload", "--listen", preloadConcurrent, "--concurrency", "4", "--hello-timeout", "1"), env)},
	)
}

// vector is a frame of docs/spec/worker-protocol-vectors.json.
type vector struct {
	Name     string `json:"name"`
	From     string `json:"from"`
	Header   header `json:"header"`
	BodyHex  string `json:"body_hex"`
	FrameHex string `json:"frame_hex"`
}

func vectors(t *testing.T) []vector {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "docs", "spec", "worker-protocol-vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Frames []vector `json:"frames"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	return file.Frames
}

func TestConformance(t *testing.T) {
	for _, tg := range targets(t) {
		t.Run(tg.name, func(t *testing.T) {
			if tg.listen != nil {
				tg.listen(t)
			}
			for _, check := range checks {
				t.Run(check.name, func(t *testing.T) { check.run(t, tg) })
			}
		})
	}
}

// checks are the requirements of the specification, each with the section
// it comes from.
var checks = []struct {
	name string
	run  func(t *testing.T, tg target)
}{
	{"3 hello is answered by ready", func(t *testing.T, tg target) {
		s := tg.open(t)
		// the worker says nothing before the gateway does
		s.conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond)) // nolint: errcheck
		if data, err := s.reader.Peek(1); err == nil {
			t.Fatalf("The worker spoke before hello: %q", data)
		}
		s.send(header{"t": "hello", "v": 1, "worker_id": 0}, nil)
		ready, stages := s.ready()
		if ready.number("v") != 1 {
			t.Errorf("ready says version %v", ready["v"])
		}
		if concurrency, has := ready["concurrency"]; has && ready.number("concurrency") < 1 {
			t.Errorf("ready says a concurrency of %v", concurrency)
		}
		if ready.number("pid") <= 0 {
			t.Errorf("ready has no pid: %v", ready)
		}
		for _, stage := range stages {
			if stage == "" {
				t.Error("A status without a stage")
			}
		}
	}},

	{"4 the members of an event", func(t *testing.T, tg target) {
		s, _ := tg.connect(t, nil)
		seen := s.call("e-1", "/items/7", []byte("a body"), header{
			"kind": "websocket", "name": "feed", "method": "PUT", "url": "/items/7?a=1&b=two",
			"headers":      map[string]string{"Accept": "*/*", "X-Custom": "a, b", "X-Unicode": "caffè"},
			"fields":       map[string]any{"a": "1", "b": "two", "n": 3, "flag": true, "text": "東京"},
			"content_type": "text/plain; charset=utf-8", "ts": 1767225600123,
			"traceparent": "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01",
		}).described(t)
		want := header{
			"id": "e-1", "kind": "websocket", "name": "feed", "method": "PUT", "path": "/items/7", "url": "/items/7?a=1&b=two",
			"headers":      map[string]any{"Accept": "*/*", "X-Custom": "a, b", "X-Unicode": "caffè"},
			"fields":       map[string]any{"a": "1", "b": "two", "n": float64(3), "flag": true, "text": "東京"},
			"content_type": "text/plain; charset=utf-8", "ts": float64(1767225600123),
			"trace_id": "0af7651916cd43dd8448eb211c80319c", "has_body": true, "body_length": float64(6),
		}
		for name, value := range want {
			if !reflect.DeepEqual(seen[name], value) {
				t.Errorf("%s: the worker saw %#v, want %#v", name, seen[name], value)
			}
		}
		// no trace when tracing is off; no body is not an empty body
		without := s.call("e-2", "/", nil, nil).described(t)
		if without["trace_id"] != "" || without["has_body"] != false || without["body_length"] != float64(0) {
			t.Errorf("An event without a trace and without a body: %v", without)
		}
		empty := s.call("e-3", "/", []byte{}, nil).described(t)
		if empty["has_body"] != true || empty["body_length"] != float64(0) {
			t.Errorf("An event with an empty body: %v", empty)
		}
	}},

	{"2 the vectors of the specification", func(t *testing.T, tg target) {
		s, _ := tg.connect(t, nil)
		sent := 0
		for _, frame := range vectors(t) {
			if frame.From != "gateway" || frame.Header.text("t") != "event" {
				continue
			}
			// the frame as the specification writes it, byte for byte
			raw, _ := hex.DecodeString(frame.FrameHex)
			s.raw(raw)
			seen := s.answer(frame.Header.text("id")).described(t)
			body, _ := hex.DecodeString(frame.BodyHex)
			for _, name := range []string{"kind", "name", "method", "path", "url", "content_type", "fields", "headers", "ts"} {
				if !reflect.DeepEqual(seen[name], frame.Header[name]) {
					t.Errorf("%s, %s: the worker saw %#v, want %#v", frame.Name, name, seen[name], frame.Header[name])
				}
			}
			if seen["body_length"] != float64(len(body)) || seen["has_body"] != frame.Header["has_body"] {
				t.Errorf("%s: a body of %v bytes, has_body %v", frame.Name, seen["body_length"], seen["has_body"])
			}
			sent++
		}
		if sent == 0 {
			t.Fatal("The vectors have no event")
		}
	}},

	{"2 a body is the bytes it is", func(t *testing.T, tg target) {
		s, _ := tg.connect(t, nil)
		every := make([]byte, 256)
		for index := range every {
			every[index] = byte(index)
		}
		got := s.call("bytes", "/echo", every, header{"content_type": "application/octet-stream"})
		if got.kind != "response" || !bytes.Equal(got.body, every) || got.status() != 200 ||
			got.contentType() != "application/octet-stream" || got.header("X-Conformance") != "echo" {
			t.Errorf("Every byte value: %s %v, %d bytes", got.kind, got.head, len(got.body))
		}
		// a body in megabytes, which no worker may take for text
		large := bytes.Repeat([]byte{0xff, 0x00, 0x7b, 0x22}, 1<<20)
		if got := s.call("large", "/echo", large, header{"content_type": "application/octet-stream"}); !bytes.Equal(got.body, large) {
			t.Errorf("A body of %d bytes came back as %d", len(large), len(got.body))
		}
		if got := s.call("empty", "/echo", []byte{}, nil); got.kind != "response" || len(got.body) != 0 {
			t.Errorf("An empty body: %s, %d bytes", got.kind, len(got.body))
		}
	}},

	{"2 what a worker does not know is ignored", func(t *testing.T, tg target) {
		s, _ := tg.connect(t, header{"a_member_of_a_later_version": map[string]any{"x": 1}})
		// a frame of a type that a later version may add
		s.send(header{"t": "a-type-of-a-later-version", "id": "x", "anything": []int{1, 2}}, []byte("with a body"))
		// a member that a later version may add
		got := s.call("known", "/echo", []byte("still served"), header{"priority": 7, "attributes": map[string]any{"a": "b"}})
		if got.kind != "response" || string(got.body) != "still served" {
			t.Errorf("After what it does not know: %s %q", got.kind, got.body)
		}
	}},

	{"5 a response has a status and headers", func(t *testing.T, tg target) {
		s, _ := tg.connect(t, nil)
		for _, code := range []int{201, 404, 503} {
			got := s.call(fmt.Sprint("status-", code), "/status", nil, header{"fields": map[string]any{"code": code}})
			if got.kind != "response" || got.status() != code || got.header("X-Code") != fmt.Sprint(code) || string(got.body) != "status" {
				t.Errorf("Status %d: %s %v %q", code, got.kind, got.head, got.body)
			}
		}
	}},

	{"5 a stream is chunks and an end", func(t *testing.T, tg target) {
		s, _ := tg.connect(t, nil)
		got := s.call("stream", "/stream", nil, header{"fields": map[string]any{"count": 5}})
		if got.kind != "stream" || string(got.body) != "chunk-0\nchunk-1\nchunk-2\nchunk-3\nchunk-4\n" {
			t.Fatalf("A stream of five: %s %q", got.kind, got.body)
		}
		// the first chunk is the head of the answer
		if got.status() != 200 || got.contentType() != "text/plain" || got.header("X-Conformance") != "stream" {
			t.Errorf("The head of the stream: %v", got.head)
		}
		// a stream of nothing still has a head and an end
		if none := s.call("none", "/stream", nil, header{"fields": map[string]any{"count": 0}}); none.kind != "stream" || len(none.body) != 0 {
			t.Errorf("A stream of nothing: %s %q", none.kind, none.body)
		}
		// and the worker goes on
		if after := s.call("after", "/echo", []byte("x"), nil); string(after.body) != "x" {
			t.Errorf("After a stream: %q", after.body)
		}
	}},

	{"5 a failure is an error, and the worker goes on", func(t *testing.T, tg target) {
		s, _ := tg.connect(t, nil)
		got := s.call("fails", "/fail", nil, nil)
		if got.kind != "error" || !strings.Contains(got.head.text("message"), "conformance failure") {
			t.Errorf("A failure: %s %v", got.kind, got.head)
		}
		if after := s.call("after", "/echo", []byte("x"), nil); after.kind != "response" || string(after.body) != "x" {
			t.Errorf("After a failure: %s %q", after.kind, after.body)
		}
	}},

	{"4 an id is any string, and each event is answered once", func(t *testing.T, tg target) {
		s, _ := tg.connect(t, nil)
		for _, id := range []string{"1", "a b", "evento-è-ü-東京", strings.Repeat("long-", 200), `"quoted"\n`, "0"} {
			if got := s.call(id, "/echo", []byte(id), nil); got.kind != "response" || string(got.body) != id {
				t.Errorf("Event %q: %s %q", id, got.kind, got.body)
			}
		}
		// many events, one after the other: each has its answer and no other
		for index := range 300 {
			id := fmt.Sprint("n-", index)
			if got := s.call(id, "/echo", []byte(id), nil); string(got.body) != id {
				t.Fatalf("Event %s was answered %q", id, got.body)
			}
		}
	}},

	{"4 a cancelled event still has its last frame", func(t *testing.T, tg target) {
		s, _ := tg.connect(t, nil)
		s.event("slow", "/sleep", nil, header{"fields": map[string]any{"ms": 1500}})
		s.send(header{"t": "cancel", "id": "slow"}, nil)
		// a cancel for what is not in flight is not an error
		s.send(header{"t": "cancel", "id": "never-sent"}, nil)
		// now, or when the work ends: a worker that cannot cancel answers as usual
		if got := s.answer("slow"); got.kind != "response" && got.kind != "error" {
			t.Errorf("A cancelled event: %s", got.kind)
		}
		if after := s.call("after", "/echo", []byte("x"), nil); string(after.body) != "x" {
			t.Errorf("After a cancelled event: %q", after.body)
		}
	}},

	{"3 answers come in any order, within the concurrency", func(t *testing.T, tg target) {
		s, ready := tg.connect(t, nil)
		concurrency := max(ready.number("concurrency"), 1)
		if concurrency == 1 {
			t.Skip("the worker takes one event at a time")
		}
		// as many as it takes, the first the slowest
		ids := []string{"slow"}
		s.event("slow", "/sleep", nil, header{"fields": map[string]any{"ms": 800}})
		for index := 1; index < concurrency; index++ {
			id := fmt.Sprint("fast-", index)
			ids = append(ids, id)
			s.event(id, "/echo", []byte(id), nil)
		}
		began := time.Now()
		all, order := s.answers(ids...)
		if order[len(order)-1] != "slow" {
			t.Errorf("The events were answered in the order %v: one waited for another", order)
		}
		for id, got := range all {
			if id != "slow" && string(got.body) != id {
				t.Errorf("Event %s was answered %q", id, got.body)
			}
		}
		if elapsed := time.Since(began); elapsed > 3*time.Second {
			t.Errorf("The answers took %s", elapsed)
		}
	}},

	{"2 an answer over the limit is an error for its event", func(t *testing.T, tg target) {
		// the gateway takes frames of a megabyte of header and 4096 bytes of body
		s, _ := tg.connect(t, header{"max_frame": maxHeader + 4096})
		over := s.call("over", "/big", nil, header{"fields": map[string]any{"n": 10000}})
		if over.kind != "error" {
			t.Fatalf("An answer of 10000 bytes where 4096 fit: %s, %d bytes", over.kind, len(over.body))
		}
		// the connection is intact
		if within := s.call("within", "/big", nil, header{"fields": map[string]any{"n": 4096}}); within.kind != "response" || len(within.body) != 4096 {
			t.Errorf("An answer of 4096 bytes: %s, %d bytes", within.kind, len(within.body))
		}
	}},

	{"6 another version is not served", func(t *testing.T, tg target) {
		s := tg.open(t)
		s.send(header{"t": "hello", "v": 99, "worker_id": 0}, nil)
		for {
			frame, _, err := s.read()
			if err != nil {
				break // it closed the connection
			}
			if kind := frame.text("t"); kind == "ready" {
				t.Fatal("The worker is ready for a gateway of version 99")
			} else if kind == "fatal" {
				break
			}
		}
		if !tg.managed() {
			// a worker that listens is still there for a gateway it understands
			again, _ := tg.connect(t, nil)
			if got := again.call("after", "/echo", []byte("x"), nil); string(got.body) != "x" {
				t.Errorf("After a gateway of another version: %q", got.body)
			}
		}
	}},

	{"7 a malformed frame costs the connection", func(t *testing.T, tg target) {
		for name, garbage := range map[string][]byte{
			"a header that is not JSON":      append([]byte{0, 0, 0, 9, 0, 0, 0, 0}, "not json!"...),
			"a header of no length":          {0, 0, 0, 0, 0, 0, 0, 0},
			"a header over the limit":        {0, 0x20, 0, 0, 0, 0, 0, 0},
			"a header that is not an object": append([]byte{0, 0, 0, 2, 0, 0, 0, 0}, "[]"...),
		} {
			s, _ := tg.connect(t, nil)
			s.conn.Write(garbage) // nolint: errcheck
			if !s.closed() {
				t.Errorf("%s: the worker keeps the connection", name)
				continue
			}
			if tg.managed() {
				if code := s.exit(); code == 0 {
					t.Errorf("%s: the worker exited with status 0", name)
				}
			}
		}
		if !tg.managed() {
			again, _ := tg.connect(t, nil)
			if got := again.call("after", "/echo", []byte("x"), nil); string(got.body) != "x" {
				t.Errorf("After a malformed frame: %q", got.body)
			}
		}
	}},

	{"3 drain and stop end a worker the gateway started", func(t *testing.T, tg target) {
		if !tg.managed() {
			t.Skip("a worker that listens is not the gateway's to stop")
		}
		s, _ := tg.connect(t, nil)
		s.call("last", "/echo", []byte("x"), nil)
		s.send(header{"t": "drain"}, nil)
		s.send(header{"t": "stop", "deadline_ms": 5000}, nil)
		if code := s.exit(); code != 0 {
			t.Errorf("The worker exited with status %d after stop", code)
		}
	}},

	{"3 the end of the connection", func(t *testing.T, tg target) {
		s, _ := tg.connect(t, nil)
		s.call("last", "/echo", []byte("x"), nil)
		s.conn.Close()
		if tg.managed() {
			// the same as stop
			if code := s.exit(); code != 0 {
				t.Errorf("The worker exited with status %d when the connection ended", code)
			}
			return
		}
		// a worker that listens serves the gateway that comes next, which
		// may use the ids of the one before
		for range 3 {
			again, ready := tg.connect(t, nil)
			if ready.number("v") != 1 {
				t.Errorf("ready on a later connection: %v", ready)
			}
			if got := again.call("last", "/echo", []byte("again"), nil); string(got.body) != "again" {
				t.Errorf("On a later connection: %q", got.body)
			}
			again.conn.Close()
		}
	}},

	{"8 an event in flight when the connection ends is not answered on the next", func(t *testing.T, tg target) {
		if tg.managed() {
			t.Skip("a worker the gateway started has one connection")
		}
		s, _ := tg.connect(t, nil)
		s.event("same", "/sleep", nil, header{"fields": map[string]any{"ms": 400}})
		time.Sleep(50 * time.Millisecond)
		s.conn.Close()
		again, _ := tg.connect(t, nil)
		if got := again.call("same", "/echo", []byte("the new one"), nil); string(got.body) != "the new one" {
			t.Errorf("The event of the new connection was answered %s %q", got.kind, got.body)
		}
		time.Sleep(500 * time.Millisecond)
		if got := again.call("after", "/echo", []byte("x"), nil); string(got.body) != "x" {
			t.Errorf("After the old event ended: %s %q", got.kind, got.body)
		}
	}},

	{"3 a first frame that is not hello is not served", func(t *testing.T, tg target) {
		s := tg.open(t)
		s.event("early", "/echo", []byte("x"), nil)
		for {
			frame, _, err := s.read()
			if err != nil {
				break // it closed the connection
			}
			if kind := frame.text("t"); kind == "ready" || frame.text("id") == "early" {
				t.Fatalf("The worker answered a gateway that did not say hello: %v", frame)
			} else if kind == "fatal" {
				if !s.closed() {
					t.Error("The worker keeps the connection of a gateway that did not say hello")
				}
				break
			}
		}
		if !tg.managed() {
			again, _ := tg.connect(t, nil)
			if got := again.call("after", "/echo", []byte("x"), nil); string(got.body) != "x" {
				t.Errorf("After a gateway that did not say hello: %q", got.body)
			}
		}
	}},

	{"8 a gateway that leaves before ready does not end the worker", func(t *testing.T, tg target) {
		if tg.managed() {
			t.Skip("a worker the gateway started ends with its connection")
		}
		// it says hello and is gone, before it has read a word: as one whose
		// time to wait for the worker is over
		for range 5 {
			s := tg.open(t)
			s.send(header{"t": "hello", "v": 1, "worker_id": 0}, nil)
			s.conn.Close()
		}
		again, _ := tg.connect(t, nil)
		if got := again.call("after", "/echo", []byte("x"), nil); string(got.body) != "x" {
			t.Errorf("After gateways that left before ready: %q", got.body)
		}
	}},

	{"8 a peer that says nothing does not keep the gateway waiting", func(t *testing.T, tg target) {
		if tg.managed() {
			t.Skip("a worker the gateway started has one connection")
		}
		// It connects and says nothing: the worker serves one connection at
		// a time, and has to give this one up for the gateway to be served.
		silent := tg.open(t)
		began := time.Now()
		again, _ := tg.connect(t, nil)
		if got := again.call("after", "/echo", []byte("x"), nil); string(got.body) != "x" {
			t.Errorf("Behind a peer that says nothing: %q", got.body)
		}
		if waited := time.Since(began); waited > 10*time.Second {
			t.Errorf("The gateway waited %s behind a peer that says nothing", waited)
		}
		if !silent.closed() {
			t.Error("The worker keeps the connection of a peer that never said hello")
		}
	}},
}
