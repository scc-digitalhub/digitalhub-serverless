// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline/pipelinetest"
)

func configuration(t *testing.T, attributes string) *Configuration {
	t.Helper()
	created, err := NewConfiguration(func(target any) error { return json.Unmarshal([]byte(attributes), target) })
	if err != nil {
		t.Fatal(err)
	}
	return created
}

func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("Timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestConfiguration(t *testing.T) {
	got := configuration(t, `{"kind": "websocket", "websocket_addr": ":9001"}`)
	if got.Name != "websocket" || got.WebSocketAddr != ":9001" || got.ChunkBytes != 160000 || got.MaxBytes != 1440000 ||
		got.TrimBytes != 1120000 || got.ProcessingInterval != 2000 || got.IsStream || got.MaxClients != 0 {
		t.Errorf("Defaults: %+v", got)
	}
	got = configuration(t, `{"name": "audio", "websocket_addr": ":9002", "chunk_bytes": 1024, "max_bytes": 4096, "trim_bytes": 2048,
		"processing_interval": 500, "is_stream": true, "max_clients": 7}`)
	if got.Name != "audio" || got.ChunkBytes != 1024 || got.MaxBytes != 4096 || got.TrimBytes != 2048 ||
		got.ProcessingInterval != 500 || !got.IsStream || got.MaxClients != 7 {
		t.Errorf("Configuration: %+v", got)
	}
	for attributes, problem := range map[string]string{
		`{}`: "websocket_addr is required",
		`{"websocket_addr": ":9001", "processing_interval": 0}`:                             "processing_interval must be positive",
		`{"websocket_addr": ":9001", "is_stream": true, "trim_bytes": 0}`:                   "trim_bytes",
		`{"websocket_addr": ":9001", "is_stream": true, "max_bytes": 10, "trim_bytes": 20}`: "trim_bytes",
		`{"websocket_addr": ":9001", "max_clients": -1}`:                                    "max_clients must not be negative",
		`{"websocket_addr": ":9001", "is_stream": "yes"}`:                                   "invalid websocket interface",
	} {
		_, err := NewConfiguration(func(target any) error { return json.Unmarshal([]byte(attributes), target) })
		if err == nil || !strings.Contains(err.Error(), problem) {
			t.Errorf("NewConfiguration(%s) = %v, want an error with %q", attributes, err, problem)
		}
	}
	// the window is of the stream mode only
	configuration(t, `{"websocket_addr": ":9001", "max_bytes": 10, "trim_bytes": 20}`)
}

func TestLatestMessage(t *testing.T) {
	var latest latestMessage
	if got := latest.Snapshot(); got != nil {
		t.Errorf("Nothing was sent, the snapshot is %q", got)
	}
	latest.Push([]byte("first"))
	latest.Push([]byte("second"))
	if got := latest.Snapshot(); string(got) != "second" {
		t.Errorf("Snapshot = %q, want the latest message", got)
	}
	// a message is due once
	if got := latest.Snapshot(); got != nil {
		t.Errorf("A second snapshot gave %q", got)
	}
	// an empty message is nothing for the function
	latest.Push([]byte{})
	if got := latest.Snapshot(); got != nil {
		t.Errorf("An empty message gave %q", got)
	}
	latest.Push([]byte("third"))
	if got := latest.Snapshot(); string(got) != "third" {
		t.Errorf("Snapshot = %q", got)
	}
}

func startInterface(t *testing.T, attributes string, pipe pipeline.Pipeline, maxClients int) (*Server, string) {
	t.Helper()
	server, err := New(Options{Configuration: configuration(t, attributes), Pipeline: pipe, MaxClients: maxClients})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		server.Shutdown(ctx) // nolint: errcheck
	})
	return server, "ws://" + server.Addr() + Path
}

func connect(t *testing.T, url string) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("Dial %s: %v", url, err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func receive(t *testing.T, conn *websocket.Conn) (int, string) {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second)) // nolint: errcheck
	messageType, message, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("Waiting for an answer: %v", err)
	}
	return messageType, string(message)
}

// nothingFor fails when a message arrives on conn within the given time. The
// connection cannot be read from afterwards.
func nothingFor(t *testing.T, conn *websocket.Conn, during time.Duration) {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(during)) // nolint: errcheck
	if _, message, err := conn.ReadMessage(); err == nil {
		t.Fatalf("Unexpected message %q", message)
	}
}

func ack(_ context.Context, ev *core.Event) (*core.Response, error) {
	return &core.Response{StatusCode: 200, ContentType: "text/plain", Body: []byte("ACK: " + string(ev.Body))}, nil
}

func TestAnswersGoToTheClientThatSentTheMessage(t *testing.T) {
	recorder := &pipelinetest.Recorder{Answer: ack}
	server, url := startInterface(t, `{"name": "chat", "websocket_addr": "127.0.0.1:0", "processing_interval": 10}`, recorder.Pipeline(), 4)
	first, second := connect(t, url), connect(t, url)
	eventually(t, "both clients", func() bool { return server.Clients() == 2 })

	// the last client to connect is not the one that speaks
	if err := first.WriteMessage(websocket.TextMessage, []byte("from the first")); err != nil {
		t.Fatal(err)
	}
	if messageType, answer := receive(t, first); messageType != websocket.TextMessage || answer != "ACK: from the first" {
		t.Errorf("The first client received %d %q", messageType, answer)
	}
	if err := second.WriteMessage(websocket.BinaryMessage, []byte("from the second")); err != nil {
		t.Fatal(err)
	}
	if _, answer := receive(t, second); answer != "ACK: from the second" {
		t.Errorf("The second client received %q", answer)
	}
	// and nobody hears the answer to another
	for _, conn := range []*websocket.Conn{first, second} {
		conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond)) // nolint: errcheck
		if _, message, err := conn.ReadMessage(); err == nil {
			t.Errorf("A client received %q, the answer to another", message)
		}
	}

	events := recorder.Events()
	if len(events) != 2 {
		t.Fatalf("%d events", len(events))
	}
	ev := events[0]
	if ev.Interface != "websocket" || ev.Name != "chat" || ev.Method != "websocket" || ev.Path != "" ||
		ev.ContentType != "application/octet-stream" || string(ev.Body) != "from the first" || len(ev.ID) != 32 || ev.Timestamp.IsZero() {
		t.Errorf("Unexpected event: %+v", ev)
	}
	// each client has an id of its own, which a function can keep state by
	if ev.Fields["connection"] == "" || ev.Fields["connection"] == events[1].Fields["connection"] {
		t.Errorf("Connections: %v and %v", ev.Fields, events[1].Fields)
	}
	if call := recorder.Calls()[0]; call.Interface != "websocket" || call.Name != "chat" || call.Operation != "process chat" {
		t.Errorf("Unexpected call: %+v", call)
	}
}

func TestTheLatestMessageOfAnIntervalIsTheOneProcessed(t *testing.T) {
	recorder := &pipelinetest.Recorder{Answer: ack}
	_, url := startInterface(t, `{"websocket_addr": "127.0.0.1:0", "processing_interval": 150}`, recorder.Pipeline(), 1)
	conn := connect(t, url)
	for _, text := range []string{"one", "two", "three"} {
		if err := conn.WriteMessage(websocket.TextMessage, []byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	if _, answer := receive(t, conn); answer != "ACK: three" {
		t.Errorf("Answer = %q, want the answer to the latest message", answer)
	}
	// one answer, not three; and nothing more while nothing is sent
	nothingFor(t, conn, 400*time.Millisecond)
	if got := len(recorder.Events()); got != 1 {
		t.Errorf("%d events for three messages of one interval", got)
	}
}

func TestStreamModeGivesEachClientItsOwnWindow(t *testing.T) {
	recorder := &pipelinetest.Recorder{Answer: func(_ context.Context, ev *core.Event) (*core.Response, error) {
		return &core.Response{StatusCode: 200, Body: bytes.ToUpper(ev.Body)}, nil
	}}
	_, url := startInterface(t, `{"websocket_addr": "127.0.0.1:0", "is_stream": true, "chunk_bytes": 4, "max_bytes": 8, "trim_bytes": 4,
		"processing_interval": 10}`, recorder.Pipeline(), 2)
	first, second := connect(t, url), connect(t, url)

	// half a chunk is not yet something for the function
	if err := first.WriteMessage(websocket.BinaryMessage, []byte("ab")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	if events := recorder.Events(); len(events) != 0 {
		t.Fatalf("An event of %q before a chunk was complete", events[0].Body)
	}
	// the chunk completes, across two messages
	first.WriteMessage(websocket.BinaryMessage, []byte("cd")) // nolint: errcheck
	if _, answer := receive(t, first); answer != "ABCD" {
		t.Errorf("First window of the first client = %q", answer)
	}
	// the other client sends meanwhile: its bytes are its own
	second.WriteMessage(websocket.BinaryMessage, []byte("wxyz")) // nolint: errcheck
	if _, answer := receive(t, second); answer != "WXYZ" {
		t.Errorf("First window of the second client = %q", answer)
	}
	first.WriteMessage(websocket.BinaryMessage, []byte("efgh")) // nolint: errcheck
	if _, answer := receive(t, first); answer != "ABCDEFGH" {
		t.Errorf("Second window of the first client = %q", answer)
	}
	// the window rolls
	first.WriteMessage(websocket.BinaryMessage, []byte("ijkl")) // nolint: errcheck
	if _, answer := receive(t, first); answer != "EFGHIJKL" {
		t.Errorf("Third window of the first client = %q", answer)
	}
}

func TestAnAnswerIsTextOrBinaryByWhatItHolds(t *testing.T) {
	recorder := &pipelinetest.Recorder{Answer: func(_ context.Context, ev *core.Event) (*core.Response, error) {
		switch string(ev.Body) {
		case "picture":
			return &core.Response{StatusCode: 200, Body: []byte{0xff, 0xd8, 0xff, 0xe0}}, nil
		case "nothing":
			return &core.Response{StatusCode: 200}, nil
		}
		return &core.Response{StatusCode: 200, Body: []byte("héllo")}, nil
	}}
	_, url := startInterface(t, `{"websocket_addr": "127.0.0.1:0", "processing_interval": 10}`, recorder.Pipeline(), 1)
	conn := connect(t, url)
	for sent, want := range map[string][2]any{
		"text":    {websocket.TextMessage, "héllo"},
		"picture": {websocket.BinaryMessage, "\xff\xd8\xff\xe0"},
		// an answer without a body is still an answer
		"nothing": {websocket.TextMessage, ""},
	} {
		if err := conn.WriteMessage(websocket.TextMessage, []byte(sent)); err != nil {
			t.Fatal(err)
		}
		if messageType, answer := receive(t, conn); messageType != want[0] || answer != want[1] {
			t.Errorf("Answer to %q = %d %q, want %v", sent, messageType, answer, want)
		}
	}
}

func TestAFailureOfTheFunctionIsNotAnAnswer(t *testing.T) {
	recorder := &pipelinetest.Recorder{Answer: func(_ context.Context, ev *core.Event) (*core.Response, error) {
		switch string(ev.Body) {
		case "raise":
			return &core.Response{StatusCode: 500, Body: []byte("Traceback (most recent call last) ...")}, nil
		case "break":
			return nil, core.ErrUpstream
		}
		return ack(context.Background(), ev)
	}}
	_, url := startInterface(t, `{"websocket_addr": "127.0.0.1:0", "processing_interval": 10}`, recorder.Pipeline(), 1)
	conn := connect(t, url)
	for _, text := range []string{"raise", "break"} {
		conn.WriteMessage(websocket.TextMessage, []byte(text)) // nolint: errcheck
		eventually(t, "the event", func() bool {
			events := recorder.Events()
			return len(events) > 0 && string(events[len(events)-1].Body) == text
		})
	}
	// the client is told nothing, and the connection goes on
	conn.WriteMessage(websocket.TextMessage, []byte("fine")) // nolint: errcheck
	if _, answer := receive(t, conn); answer != "ACK: fine" {
		t.Errorf("Answer = %q", answer)
	}
}

func TestNoMoreClientsThanAllowed(t *testing.T) {
	for name, test := range map[string]struct {
		attributes string
		fromPool   int
		allowed    int
	}{
		"as many as the workload takes calls": {`{"websocket_addr": "127.0.0.1:0"}`, 2, 2},
		"as many as the configuration says":   {`{"websocket_addr": "127.0.0.1:0", "max_clients": 3}`, 1, 3},
		"one when nothing says":               {`{"websocket_addr": "127.0.0.1:0"}`, 0, 1},
	} {
		t.Run(name, func(t *testing.T) {
			server, url := startInterface(t, test.attributes, (&pipelinetest.Recorder{}).Pipeline(), test.fromPool)
			var conns []*websocket.Conn
			for range test.allowed {
				conns = append(conns, connect(t, url))
			}
			_, response, err := websocket.DefaultDialer.Dial(url, nil)
			if err == nil {
				t.Fatal("One client too many was accepted")
			}
			if response == nil || response.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("One client too many: %v %v, want 503", response, err)
			}
			body, _ := io.ReadAll(response.Body)
			if !strings.Contains(string(body), "too many websocket connections") {
				t.Errorf("Body = %q", body)
			}
			// A client leaves: its place is free again. A client is counted a
			// moment after its handshake is answered, so all of them are waited
			// for first: "one fewer" would otherwise be true too early.
			eventually(t, "the clients to be counted", func() bool { return server.Clients() == test.allowed })
			conns[0].Close()
			eventually(t, "the place to be free", func() bool { return server.Clients() == test.allowed-1 })
			connect(t, url)
		})
	}
}

func TestOnlyWebSocketsOnItsPath(t *testing.T) {
	server, _ := startInterface(t, `{"websocket_addr": "127.0.0.1:0"}`, (&pipelinetest.Recorder{}).Pipeline(), 1)
	base := "http://" + server.Addr()
	for path, want := range map[string]int{"/ws": http.StatusBadRequest, "/": http.StatusNotFound, "/other": http.StatusNotFound} {
		response, err := http.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != want {
			t.Errorf("GET %s = %d, want %d", path, response.StatusCode, want)
		}
	}
	// a plain request took no place
	if got := server.Clients(); got != 0 {
		t.Errorf("Clients() = %d", got)
	}
	connect(t, "ws://"+server.Addr()+Path)
}

func TestAClientThatLeavesCancelsItsCall(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan struct{})
	pipe := pipelinetest.Func(func(ctx context.Context, _ pipeline.Call, _ *core.Event) (*core.Response, error) {
		close(started)
		<-ctx.Done()
		close(cancelled)
		return nil, ctx.Err()
	})
	server, url := startInterface(t, `{"websocket_addr": "127.0.0.1:0", "processing_interval": 10}`, pipe, 1)
	conn := connect(t, url)
	conn.WriteMessage(websocket.TextMessage, []byte("long question")) // nolint: errcheck
	<-started
	conn.Close()
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("The call of a client that left went on")
	}
	eventually(t, "the client to be gone", func() bool { return server.Clients() == 0 })
}

func TestShutdownLetsTheAnswerInFlightReachItsClient(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	pipe := pipelinetest.Func(func(_ context.Context, _ pipeline.Call, ev *core.Event) (*core.Response, error) {
		close(started)
		<-release
		return ack(context.Background(), ev)
	})
	server, err := New(Options{Configuration: configuration(t, `{"websocket_addr": "127.0.0.1:0", "processing_interval": 10}`), Pipeline: pipe, MaxClients: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	address := server.Addr()
	conn, idle := connect(t, "ws://"+address+Path), connect(t, "ws://"+address+Path)
	conn.WriteMessage(websocket.TextMessage, []byte("last words")) // nolint: errcheck
	<-started

	stopped := make(chan struct{})
	go func() {
		server.Shutdown(context.Background()) // nolint: errcheck
		close(stopped)
	}()
	// while it drains no client is taken any more
	eventually(t, "the shutdown to begin", func() bool {
		server.mu.Lock()
		defer server.mu.Unlock()
		return server.closing
	})
	if server.reserve() {
		t.Error("A client was given a place during the shutdown")
	}
	select {
	case <-stopped:
		t.Fatal("Shutdown returned while a message was with the workload")
	default:
	}
	close(release)
	if _, answer := receive(t, conn); answer != "ACK: last words" {
		t.Errorf("Answer = %q", answer)
	}
	<-stopped
	// then both clients are told that the server goes away
	for _, client := range []*websocket.Conn{conn, idle} {
		client.SetReadDeadline(time.Now().Add(5 * time.Second)) // nolint: errcheck
		_, _, err := client.ReadMessage()
		var closed *websocket.CloseError
		if !errors.As(err, &closed) || closed.Code != websocket.CloseGoingAway {
			t.Errorf("After the shutdown a client read %v, want a close with 'going away'", err)
		}
	}
	if got := server.Clients(); got != 0 {
		t.Errorf("Clients() = %d after the shutdown", got)
	}
}

func TestShutdownDoesNotWaitForEver(t *testing.T) {
	started := make(chan struct{})
	pipe := pipelinetest.Func(func(ctx context.Context, _ pipeline.Call, _ *core.Event) (*core.Response, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	server, err := New(Options{Configuration: configuration(t, `{"websocket_addr": "127.0.0.1:0", "processing_interval": 10}`), Pipeline: pipe})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	conn := connect(t, "ws://"+server.Addr()+Path)
	conn.WriteMessage(websocket.TextMessage, []byte("endless")) // nolint: errcheck
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	begin := time.Now()
	server.Shutdown(ctx) // nolint: errcheck
	if took := time.Since(begin); took > 3*time.Second {
		t.Errorf("Shutdown took %s with a call that does not end", took)
	}
}

func TestShutdownDoesNotWaitForAClientThatDoesNotRead(t *testing.T) {
	// answers larger than the buffers between the two ends hold
	answered := make(chan struct{}, 64)
	pipe := pipelinetest.Func(func(context.Context, pipeline.Call, *core.Event) (*core.Response, error) {
		answered <- struct{}{}
		return &core.Response{StatusCode: 200, Body: bytes.Repeat([]byte("x"), 8<<20)}, nil
	})
	server, err := New(Options{Configuration: configuration(t, `{"websocket_addr": "127.0.0.1:0", "processing_interval": 5}`), Pipeline: pipe})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	// a client that sends and never reads what comes back: the answer is
	// stuck on its way out
	conn := connect(t, "ws://"+server.Addr()+Path)
	conn.WriteMessage(websocket.TextMessage, []byte("question")) // nolint: errcheck
	<-answered
	time.Sleep(100 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	begin := time.Now()
	server.Shutdown(ctx) // nolint: errcheck
	if took := time.Since(begin); took > 5*time.Second {
		t.Errorf("Shutdown took %s with a client that does not read its answers", took)
	}
}

func TestAClientThatVanishesGivesUpItsPlace(t *testing.T) {
	recorder := &pipelinetest.Recorder{Answer: ack}
	server, err := New(Options{
		Configuration: configuration(t, `{"websocket_addr": "127.0.0.1:0", "processing_interval": 10}`),
		Pipeline:      recorder.Pipeline(), MaxClients: 1,
		PingInterval: 40 * time.Millisecond, PongTimeout: 60 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer server.Shutdown(context.Background()) // nolint: errcheck
	url := "ws://" + server.Addr() + Path

	// A client whose connection stays open and that is not there any more:
	// it reads nothing, so it answers no ping. It holds the only place.
	vanished := connect(t, url)
	eventually(t, "the client to be counted", func() bool { return server.Clients() == 1 })
	if _, response, err := websocket.DefaultDialer.Dial(url, nil); err == nil || response == nil || response.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("A second client while the place is taken: %v %v, want 503", response, err)
	}
	eventually(t, "the place of the vanished client to be free", func() bool { return server.Clients() == 0 })
	if _, _, err := vanished.ReadMessage(); err == nil {
		t.Error("The connection of the vanished client is still open")
	}

	// A client that is there keeps its place for as long as it likes: it
	// answers the pings while it waits for messages, without sending any.
	present := connect(t, url)
	pings := make(chan struct{}, 64)
	present.SetPingHandler(func(data string) error {
		pings <- struct{}{}
		return present.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(time.Second))
	})
	read := make(chan string, 4)
	go func() {
		for {
			_, message, err := present.ReadMessage()
			if err != nil {
				close(read)
				return
			}
			read <- string(message)
		}
	}()
	for range 6 {
		select {
		case <-pings:
		case <-time.After(5 * time.Second):
			t.Fatal("The client was not pinged")
		}
	}
	if got := server.Clients(); got != 1 {
		t.Fatalf("Clients() = %d: a client that answers its pings lost its place", got)
	}
	present.WriteMessage(websocket.TextMessage, []byte("still here")) // nolint: errcheck
	select {
	case answer := <-read:
		if answer != "ACK: still here" {
			t.Errorf("Answer = %q", answer)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("No answer after six pings")
	}
}

func TestAClientThatOnlySendsKeepsItsPlace(t *testing.T) {
	// It never reads, so it answers no ping, but its messages show it is there.
	recorder := &pipelinetest.Recorder{Answer: func(context.Context, *core.Event) (*core.Response, error) {
		return &core.Response{StatusCode: 204}, nil
	}}
	server, err := New(Options{
		Configuration: configuration(t, `{"websocket_addr": "127.0.0.1:0", "processing_interval": 10}`),
		Pipeline:      recorder.Pipeline(),
		PingInterval:  40 * time.Millisecond, PongTimeout: 60 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer server.Shutdown(context.Background()) // nolint: errcheck
	conn := connect(t, "ws://"+server.Addr()+Path)
	for index := range 12 {
		if err := conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprint("reading ", index))); err != nil {
			t.Fatalf("Message %d could not be sent: %v", index, err)
		}
		time.Sleep(30 * time.Millisecond)
	}
	if got := server.Clients(); got != 1 {
		t.Errorf("Clients() = %d: a client that keeps sending lost its place", got)
	}
}

func TestAMessageOverTheLimitEndsTheConnection(t *testing.T) {
	recorder := &pipelinetest.Recorder{Answer: ack}
	server, err := New(Options{
		Configuration: configuration(t, `{"websocket_addr": "127.0.0.1:0", "processing_interval": 10}`),
		Pipeline:      recorder.Pipeline(), MaxMessageSize: 16,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer server.Shutdown(context.Background()) // nolint: errcheck
	conn := connect(t, "ws://"+server.Addr()+Path)
	conn.WriteMessage(websocket.TextMessage, []byte("fits")) // nolint: errcheck
	if _, answer := receive(t, conn); answer != "ACK: fits" {
		t.Errorf("Answer = %q", answer)
	}
	conn.WriteMessage(websocket.BinaryMessage, bytes.Repeat([]byte("x"), 17)) // nolint: errcheck
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))                     // nolint: errcheck
	_, _, err = conn.ReadMessage()
	var closed *websocket.CloseError
	if !errors.As(err, &closed) || closed.Code != websocket.CloseMessageTooBig {
		t.Errorf("After a message over the limit the client read %v, want a close with 'message too big'", err)
	}
	eventually(t, "the client to be gone", func() bool { return server.Clients() == 0 })
}

func TestManyClientsAtOnce(t *testing.T) {
	var calls atomic.Int32
	recorder := &pipelinetest.Recorder{Answer: func(ctx context.Context, ev *core.Event) (*core.Response, error) {
		calls.Add(1)
		return ack(ctx, ev)
	}}
	server, url := startInterface(t, `{"websocket_addr": "127.0.0.1:0", "processing_interval": 5, "max_clients": 20}`, recorder.Pipeline(), 1)
	var wg sync.WaitGroup
	failures := make(chan string, 20)
	for client := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, _, err := websocket.DefaultDialer.Dial(url, nil)
			if err != nil {
				failures <- err.Error()
				return
			}
			defer conn.Close()
			for round := range 5 {
				text := fmt.Sprintf("client %d round %d", client, round)
				if err := conn.WriteMessage(websocket.TextMessage, []byte(text)); err != nil {
					failures <- err.Error()
					return
				}
				conn.SetReadDeadline(time.Now().Add(5 * time.Second)) // nolint: errcheck
				_, answer, err := conn.ReadMessage()
				if err != nil || string(answer) != "ACK: "+text {
					failures <- fmt.Sprintf("%s: answered %q, %v", text, answer, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(failures)
	for failure := range failures {
		t.Error(failure)
	}
	if got := calls.Load(); got != 100 {
		t.Errorf("%d calls for 100 messages", got)
	}
	eventually(t, "the clients to be gone", func() bool { return server.Clients() == 0 })
}

func TestNewRefusesWhatCannotWork(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Error("Expected an interface without configuration to be refused")
	}
	// a port that is taken fails the start
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	server, err := New(Options{
		Configuration: configuration(t, fmt.Sprintf(`{"websocket_addr": %q}`, listener.Addr().String())),
		Pipeline:      (&pipelinetest.Recorder{}).Pipeline(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err == nil {
		t.Error("Expected the start to fail: the port is taken")
	}
}
