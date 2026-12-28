// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
)

// socketServer is a workload that is a WebSocket server already.
type socketServer struct {
	base      *url.URL
	transport http.RoundTripper
}

func (s socketServer) Invoke(context.Context, *core.Event) (*core.Response, error) {
	return nil, core.ErrUnsupported
}
func (s socketServer) Ready(context.Context) error  { return nil }
func (s socketServer) Close(context.Context) error  { return nil }
func (s socketServer) Transport() http.RoundTripper { return s.transport }
func (s socketServer) BaseURL() *url.URL            { return s.base }

// relayed puts the interface, with a real pipeline, in front of a server, and
// returns its address and the spans of its calls.
func relayed(t *testing.T, handler http.Handler, maxInFlight int) (string, *tracetest.SpanRecorder) {
	t.Helper()
	backend := httptest.NewServer(handler)
	t.Cleanup(backend.Close)
	base, _ := url.Parse(backend.URL)
	transport := &http.Transport{DisableCompression: true}
	t.Cleanup(transport.CloseIdleConnections)
	workload := socketServer{base: base, transport: transport}
	spans := tracetest.NewSpanRecorder()
	gateway, err := pipeline.New(workload, pipeline.Options{
		MaxInFlight: maxInFlight, QueueTimeout: 100 * time.Millisecond,
		TracerProvider: sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)),
	})
	if err != nil {
		t.Fatal(err)
	}
	configuration, err := NewPassThroughConfiguration(func(target any) error {
		return json.Unmarshal([]byte(`{"kind": "websocket", "name": "chat", "websocket_addr": "127.0.0.1:0"}`), target)
	})
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewPassThrough(PassThroughOptions{Configuration: configuration, Upstream: workload, Pipeline: gateway})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		server.Shutdown(ctx) // nolint: errcheck
	})
	return server.Addr(), spans
}

func lastSpan(t *testing.T, spans *tracetest.SpanRecorder, count int) map[string]string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for len(spans.Ended()) < count && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	ended := spans.Ended()
	if len(ended) < count {
		t.Fatalf("%d spans ended, of %d", len(ended), count)
	}
	last := ended[len(ended)-1]
	found := map[string]string{"name": last.Name()}
	for _, kv := range last.Attributes() {
		found[string(kv.Key)] = kv.Value.Emit()
	}
	return found
}

// rooms is a WebSocket server with what such servers have: a path for each
// room, a subprotocol, pings of its own, and a page next to the socket.
func rooms() http.Handler {
	upgrader := websocket.Upgrader{Subprotocols: []string{"chat.v2"}, EnableCompression: true}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		room, isRoom := strings.CutPrefix(r.URL.Path, "/rooms/")
		if !isRoom {
			fmt.Fprint(w, "a page of the server")
			return
		}
		conn, err := upgrader.Upgrade(w, r, http.Header{"X-Room": {room}})
		if err != nil {
			return
		}
		defer conn.Close()
		conn.WriteControl(websocket.PingMessage, []byte("ping of the server"), time.Now().Add(time.Second)) // nolint: errcheck
		for {
			kind, message, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if string(message) == "bye" {
				conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4001, "left "+room), time.Now().Add(time.Second)) // nolint: errcheck
				return
			}
			conn.WriteMessage(kind, append([]byte(room+": "), message...)) // nolint: errcheck
		}
	})
}

func TestTheConnectionsOfAWebSocketServerAreRelayed(t *testing.T) {
	address, spans := relayed(t, rooms(), 0)
	dialer := websocket.Dialer{Subprotocols: []string{"chat.v1", "chat.v2"}, EnableCompression: true}
	conn, response, err := dialer.Dial("ws://"+address+"/rooms/blue?since=10", http.Header{"Authorization": {"Bearer t"}})
	if err != nil {
		t.Fatal(err)
	}
	// the handshake is between the client and the server: the path, the
	// subprotocol they chose, the extension, the headers of the answer
	if response.Header.Get("X-Room") != "blue" || conn.Subprotocol() != "chat.v2" ||
		!strings.Contains(response.Header.Get("Sec-Websocket-Extensions"), "permessage-deflate") {
		t.Errorf("The handshake: %v, subprotocol %q", response.Header, conn.Subprotocol())
	}
	// and so are the pings: that of the server reaches the client
	pinged := make(chan string, 1)
	conn.SetPingHandler(func(data string) error {
		pinged <- data
		return conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(time.Second))
	})
	for _, text := range []string{"one", "two", "three"} {
		conn.WriteMessage(websocket.TextMessage, []byte(text)) // nolint: errcheck
		if _, message, err := conn.ReadMessage(); err != nil || string(message) != "blue: "+text {
			t.Fatalf("Got %q, %v", message, err)
		}
	}
	select {
	case data := <-pinged:
		if data != "ping of the server" {
			t.Errorf("Ping: %q", data)
		}
	default:
		t.Error("The ping of the server did not reach the client")
	}
	// the server closes, with its own status and reason
	conn.WriteMessage(websocket.BinaryMessage, []byte("bye")) // nolint: errcheck
	_, _, err = conn.ReadMessage()
	if closed, is := err.(*websocket.CloseError); !is || closed.Code != 4001 || closed.Text != "left blue" {
		t.Errorf("The end of the connection: %v", err)
	}
	conn.Close()

	span := lastSpan(t, spans, 1)
	if span["name"] != "websocket" || span["dh.interface"] != "websocket" || span["dh.interface.name"] != "chat" ||
		span["url.path"] != "/rooms/blue" || span["http.response.status_code"] != "101" {
		t.Errorf("Span: %v", span)
	}
	if span["dh.websocket.messages.received"] != "4" || span["dh.websocket.messages.sent"] != "3" || span["dh.websocket.close_code"] != "4001" {
		t.Errorf("Messages on the span: %v", span)
	}
}

func TestWhatIsNotAnUpgradeIsRelayedLikeAnyRequest(t *testing.T) {
	address, spans := relayed(t, rooms(), 0)
	response, err := http.Get("http://" + address + "/about")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 200 || string(body) != "a page of the server" {
		t.Errorf("Got %d %q", response.StatusCode, body)
	}
	if span := lastSpan(t, spans, 1); span["name"] != "GET" || span["dh.websocket.messages.received"] != "" {
		t.Errorf("Span: %v", span)
	}
	// an upgrade the server refuses is the server's answer
	if _, response, err := websocket.DefaultDialer.Dial("ws://"+address+"/about", nil); err == nil || response == nil || response.StatusCode != 200 {
		t.Errorf("An upgrade where there is no socket: %v, %v", response, err)
	}
}

func TestAConnectionIsACallInFlightWhileItIsOpen(t *testing.T) {
	// the workload takes two calls at a time: two connections, and no third
	address, _ := relayed(t, rooms(), 2)
	var open []*websocket.Conn
	for range 2 {
		conn, _, err := websocket.DefaultDialer.Dial("ws://"+address+"/rooms/red", nil)
		if err != nil {
			t.Fatal(err)
		}
		open = append(open, conn)
	}
	_, response, err := websocket.DefaultDialer.Dial("ws://"+address+"/rooms/red", nil)
	if err == nil || response == nil || response.StatusCode != http.StatusServiceUnavailable || response.Header.Get(core.GatewayErrorHeader) != "busy" {
		t.Fatalf("A third connection: %v, %v", response, err)
	}
	// a place is free again when a connection ends
	open[0].Close()
	deadline := time.Now().Add(2 * time.Second)
	for {
		conn, _, err := websocket.DefaultDialer.Dial("ws://"+address+"/rooms/red", nil)
		if err == nil {
			conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("No place after a connection ended: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	open[1].Close()
}

func TestTheAttributesOfAnInterfaceInFrontOfAServer(t *testing.T) {
	decode := func(text string) func(any) error {
		return func(target any) error { return json.Unmarshal([]byte(text), target) }
	}
	for text, wrong := range map[string]string{
		`{"kind": "websocket", "websocket_addr": ":9001"}`:                 "",
		`{"kind": "websocket", "name": "chat", "websocket_addr": ":9001"}`: "",
		`{"kind": "websocket"}`: "websocket_addr is required",
		`{"kind": "websocket", "websocket_addr": ":9001", "max_clients": 4}`:                     "workload.maxInFlight bounds them",
		`{"kind": "websocket", "websocket_addr": ":9001", "is_stream": true, "chunk_bytes": 10}`: "chunk_bytes, is_stream shape the events of a function",
		`{"kind": "websocket", "websocket_addr": ":9001", "processing_interval": 100}`:           "processing_interval shape the events of a function",
	} {
		_, err := NewPassThroughConfiguration(decode(text))
		if (wrong == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), wrong)) {
			t.Errorf("%s: %v, want %q", text, err, wrong)
		}
	}
}
