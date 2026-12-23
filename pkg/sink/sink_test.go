// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package sink_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/gorilla/websocket"
	"github.com/pion/rtp"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/sink"
	mjpegsink "github.com/scc-digitalhub/digitalhub-serverless/pkg/sink/mjpeg"
	websocketsink "github.com/scc-digitalhub/digitalhub-serverless/pkg/sink/websocket"
)

func create(t *testing.T, attributes string) sink.Sink {
	t.Helper()
	created, err := sink.New(json.RawMessage(attributes), nil)
	if err != nil {
		t.Fatalf("sink.New(%s): %v", attributes, err)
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
		time.Sleep(5 * time.Millisecond)
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

func TestNewKnowsEveryKindAndRefusesTheRest(t *testing.T) {
	for kind, attributes := range map[string]string{
		"rtsp":      `{"kind": "rtsp"}`,
		"mjpeg":     `{"kind": "mjpeg"}`,
		"websocket": `{"kind": "websocket", "url": "ws://consumer/frames"}`,
		"webhook":   `{"kind": "webhook", "url": "http://consumer/results"}`,
	} {
		if got := create(t, attributes).Kind(); got != kind {
			t.Errorf("Kind of %s = %q", attributes, got)
		}
	}
	if len(sink.Kinds) != 4 {
		t.Errorf("Kinds = %v", sink.Kinds)
	}
	for attributes, problem := range map[string]string{
		`{"kind": "kafka"}`:             `unknown kind "kafka"`,
		`{}`:                            "kind is required",
		`[]`:                            "invalid sink",
		`{"kind": "webhook"}`:           "url is required",
		`{"kind": "webhook", "url": 7}`: "failed to parse webhook sink configuration",
		`{"kind": "websocket"}`:         "url is required",
		`{"kind": "websocket", "url": "ws://x", "messageType": "invalid"}`: "invalid message type",
		`{"kind": "rtsp", "type": "invalid"}`:                              "invalid rtsp type",
		`{"kind": "rtsp", "type": "audio", "sample_rate": 0}`:              "must be positive",
		`{"kind": "rtsp", "rtp_port": 8001}`:                               "rtp_port must be an even port",
		`{"kind": "mjpeg", "port": "eighty"}`:                              "failed to parse mjpeg sink configuration",
	} {
		_, err := sink.New(json.RawMessage(attributes), nil)
		if err == nil || !strings.Contains(err.Error(), problem) {
			t.Errorf("sink.New(%s) = %v, want an error with %q", attributes, err, problem)
		}
	}
}

// mjpegClient reads the frames of an MJPEG stream.
type mjpegClient struct {
	response *http.Response
	reader   *bufio.Reader
}

func openMJPEG(t *testing.T, url string) *mjpegClient {
	t.Helper()
	// a frame that does not come fails the test, it does not hang it
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { response.Body.Close() })
	return &mjpegClient{response: response, reader: bufio.NewReader(response.Body)}
}

// next reads one part and returns its boundary line, content type and body.
func (c *mjpegClient) next() (boundary, contentType string, frame []byte, err error) {
	if boundary, err = c.reader.ReadString('\n'); err != nil {
		return "", "", nil, err
	}
	length := 0
	for {
		line, err := c.reader.ReadString('\n')
		if err != nil {
			return "", "", nil, err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			break
		}
		name, value, _ := strings.Cut(line, ": ")
		switch name {
		case "Content-Type":
			contentType = value
		case "Content-Length":
			fmt.Sscan(value, &length) // nolint: errcheck
		}
	}
	frame = make([]byte, length)
	if _, err = io.ReadFull(c.reader, frame); err != nil {
		return "", "", nil, err
	}
	// the line break that ends the part
	if _, err = c.reader.Discard(2); err != nil {
		return "", "", nil, err
	}
	return strings.TrimSpace(boundary), contentType, frame, nil
}

func TestMJPEGSinkServesFramesToItsClients(t *testing.T) {
	created := create(t, `{"kind": "mjpeg", "port": 0, "path": "/processed", "boundary": "testframe"}`)
	if err := created.Start(); err != nil {
		t.Fatal(err)
	}
	address := created.(*mjpegsink.Sink).Addr()

	// a frame written while nobody watches is lost, not kept
	if err := created.Write(context.Background(), []byte("nobody sees this"), nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)

	first, second := openMJPEG(t, "http://"+address+"/processed"), openMJPEG(t, "http://"+address+"/processed")
	for _, client := range []*mjpegClient{first, second} {
		if got := client.response.Header.Get("Content-Type"); got != "multipart/x-mixed-replace; boundary=testframe" {
			t.Errorf("Content-Type = %q", got)
		}
	}
	for _, text := range []string{"frame one", "frame two with\r\n--testframe inside"} {
		if err := created.Write(context.Background(), []byte(text), map[string]any{"frame_num": 1}); err != nil {
			t.Fatal(err)
		}
		for _, client := range []*mjpegClient{first, second} {
			boundary, contentType, frame, err := client.next()
			if err != nil {
				t.Fatal(err)
			}
			if boundary != "--testframe" || contentType != "image/jpeg" || string(frame) != text {
				t.Errorf("Part = %q %q %q, want the frame %q", boundary, contentType, frame, text)
			}
		}
	}

	// another path is not the stream
	response, err := http.Get("http://" + address + "/other")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Errorf("GET /other = %d, want 404", response.StatusCode)
	}

	// stopping ends the streams of the clients
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := created.Stop(ctx); err != nil {
		t.Errorf("Stop: %v", err)
	}
	if _, _, _, err := first.next(); err == nil {
		t.Error("A client still received a frame after the stop")
	}
	if err := created.Write(context.Background(), []byte("late"), nil); err == nil {
		t.Error("Expected a write after the stop to be refused")
	}
	if err := created.Stop(ctx); err != nil {
		t.Errorf("A second Stop: %v", err)
	}
}

func TestMJPEGSinkFailsToStartOnATakenPort(t *testing.T) {
	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	created := create(t, fmt.Sprintf(`{"kind": "mjpeg", "port": %d}`, listener.Addr().(*net.TCPAddr).Port))
	if err := created.Start(); err == nil {
		created.Stop(context.Background()) // nolint: errcheck
		t.Fatal("Expected the start to fail: the port is taken")
	}
	// stopping what never started is harmless
	if err := created.Stop(context.Background()); err != nil {
		t.Errorf("Stop: %v", err)
	}
}

func TestMJPEGSinkDoesNotWaitForASlowClient(t *testing.T) {
	created := create(t, `{"kind": "mjpeg", "port": 0}`)
	if err := created.Start(); err != nil {
		t.Fatal(err)
	}
	defer created.Stop(context.Background()) // nolint: errcheck
	// a client that connects and never reads
	conn, err := net.Dial("tcp", created.(*mjpegsink.Sink).Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprint(conn, "GET /stream HTTP/1.1\r\nHost: sink\r\n\r\n")
	time.Sleep(50 * time.Millisecond)

	frame := bytes.Repeat([]byte("x"), 256<<10)
	begin := time.Now()
	for range 100 {
		if err := created.Write(context.Background(), frame, nil); err != nil {
			t.Fatal(err)
		}
	}
	// 25 MB to a client that takes none of it
	if took := time.Since(begin); took > 5*time.Second {
		t.Errorf("100 frames took %s with a client that does not read", took)
	}
}

func TestWebhookSinkSendsEachAnswer(t *testing.T) {
	type received struct {
		method, body string
		header       http.Header
	}
	var mu sync.Mutex
	var requests []received
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, received{r.Method, string(body), r.Header.Clone()})
		mu.Unlock()
	}))
	defer server.Close()

	created := create(t, fmt.Sprintf(`{"kind": "webhook", "url": %q, "method": "PUT", "timeout": 5, "maxRetries": 1,
		"headers": {"Authorization": "Bearer test-token", "Content-Type": "application/json"}}`, server.URL+"/results"))
	if err := created.Start(); err != nil {
		t.Fatal(err)
	}
	if err := created.Write(context.Background(), []byte(`{"frame": 1}`), nil); err != nil {
		t.Fatal(err)
	}
	if err := created.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 1 || requests[0].method != "PUT" || requests[0].body != `{"frame": 1}` ||
		requests[0].header.Get("Authorization") != "Bearer test-token" || requests[0].header.Get("Content-Type") != "application/json" {
		t.Errorf("Unexpected requests: %+v", requests)
	}

	// the defaults: POST, and a content type that says nothing of the body
	requests = nil
	plain := create(t, fmt.Sprintf(`{"kind": "webhook", "url": %q}`, server.URL))
	if err := plain.Write(context.Background(), []byte{0xff, 0xd8}, nil); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 1 || requests[0].method != "POST" || requests[0].header.Get("Content-Type") != "application/octet-stream" {
		t.Errorf("Unexpected requests: %+v", requests)
	}
}

func TestWebhookSinkTriesAgain(t *testing.T) {
	var attempts atomic.Int32
	var bodies sync.Map
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		attempt := attempts.Add(1)
		bodies.Store(attempt, string(body))
		if attempt < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()

	created := create(t, fmt.Sprintf(`{"kind": "webhook", "url": %q, "maxRetries": 3, "retryDelay": 0}`, server.URL))
	if err := created.Write(context.Background(), []byte("payload"), nil); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if attempts.Load() != 3 {
		t.Errorf("%d attempts, want 3", attempts.Load())
	}
	// every attempt carries the whole body
	for attempt := int32(1); attempt <= 3; attempt++ {
		if body, _ := bodies.Load(attempt); body != "payload" {
			t.Errorf("Attempt %d had the body %q", attempt, body)
		}
	}

	// a destination that keeps failing: the attempts end, with the last error
	attempts.Store(-100)
	failing := create(t, fmt.Sprintf(`{"kind": "webhook", "url": %q, "maxRetries": 2, "retryDelay": 0}`, server.URL))
	err := failing.Write(context.Background(), []byte("payload"), nil)
	if err == nil || !strings.Contains(err.Error(), "after 3 attempts") || !strings.Contains(err.Error(), "status 503") {
		t.Errorf("Write = %v, want a failure after 3 attempts with the status", err)
	}
	if got := attempts.Load(); got != -97 {
		t.Errorf("%d attempts, want 3", got+100)
	}
}

func TestWebhookSinkGivesUpWhenAskedTo(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	// between two attempts it waits a second: the stop must not
	created := create(t, fmt.Sprintf(`{"kind": "webhook", "url": %q, "maxRetries": 10, "retryDelay": 1}`, server.URL))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	begin := time.Now()
	err := created.Write(ctx, []byte("payload"), nil)
	if err == nil || time.Since(begin) > 900*time.Millisecond {
		t.Errorf("Write = %v after %s, want it to give up when the context ends", err, time.Since(begin))
	}
	if attempts.Load() != 1 {
		t.Errorf("%d attempts", attempts.Load())
	}
}

// websocketServer is a destination of the websocket sink.
type websocketServer struct {
	server   *httptest.Server
	messages chan [2]any // message type, body
	mu       sync.Mutex
	conns    []*websocket.Conn
	accepted atomic.Int32
}

func newWebsocketServer(t *testing.T) *websocketServer {
	t.Helper()
	destination := &websocketServer{messages: make(chan [2]any, 64)}
	upgrader := websocket.Upgrader{}
	destination.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		destination.mu.Lock()
		destination.conns = append(destination.conns, conn)
		destination.mu.Unlock()
		destination.accepted.Add(1)
		defer conn.Close()
		for {
			messageType, message, err := conn.ReadMessage()
			if err != nil {
				return
			}
			destination.messages <- [2]any{messageType, string(message)}
		}
	}))
	t.Cleanup(destination.server.Close)
	return destination
}

func (s *websocketServer) url() string {
	return "ws" + strings.TrimPrefix(s.server.URL, "http") + "/frames"
}

// drop closes the connections the destination holds.
func (s *websocketServer) drop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, conn := range s.conns {
		conn.Close()
	}
	s.conns = nil
}

func (s *websocketServer) next(t *testing.T) [2]any {
	t.Helper()
	select {
	case message := <-s.messages:
		return message
	case <-time.After(5 * time.Second):
		t.Fatal("Timed out waiting for a WebSocket message")
		return [2]any{}
	}
}

func TestWebSocketSinkSendsEachAnswerAsAMessage(t *testing.T) {
	destination := newWebsocketServer(t)
	for messageType, want := range map[string]int{"binary": websocket.BinaryMessage, "text": websocket.TextMessage, "": websocket.BinaryMessage} {
		attributes := fmt.Sprintf(`{"kind": "websocket", "url": %q, "timeout": 5, "messageType": %q}`, destination.url(), messageType)
		if messageType == "" {
			attributes = fmt.Sprintf(`{"kind": "websocket", "url": %q}`, destination.url())
		}
		created := create(t, attributes)
		if err := created.Start(); err != nil {
			t.Fatal(err)
		}
		for _, text := range []string{"one", "two"} {
			if err := created.Write(context.Background(), []byte(text), nil); err != nil {
				t.Fatal(err)
			}
			if got := destination.next(t); got[0] != want || got[1] != text {
				t.Errorf("messageType %q: received %v, want %d %q", messageType, got, want, text)
			}
		}
		if err := created.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := created.Write(context.Background(), []byte("late"), nil); err == nil {
			t.Error("Expected a write after the stop to be refused")
		}
	}
}

func TestWebSocketSinkConnectsAgain(t *testing.T) {
	destination := newWebsocketServer(t)
	created := create(t, fmt.Sprintf(`{"kind": "websocket", "url": %q}`, destination.url()))
	created.(*websocketsink.Sink).ReconnectInterval = 20 * time.Millisecond
	if err := created.Start(); err != nil {
		t.Fatal(err)
	}
	defer created.Stop(context.Background()) // nolint: errcheck
	if err := created.Write(context.Background(), []byte("before"), nil); err != nil {
		t.Fatal(err)
	}
	destination.next(t)

	// the destination closes the connection: the sink notices without having
	// to write, and comes back on its own
	destination.drop()
	eventually(t, "a second connection", func() bool { return destination.accepted.Load() == 2 })
	eventually(t, "the sink to be connected", created.(*websocketsink.Sink).Connected)
	if err := created.Write(context.Background(), []byte("after"), nil); err != nil {
		t.Fatal(err)
	}
	if got := destination.next(t); got[1] != "after" {
		t.Errorf("Received %v", got)
	}
}

func TestWebSocketSinkStartsWithoutItsDestination(t *testing.T) {
	// The port is the test's from the start, so that no other test takes it,
	// but nothing answers on it yet: a connection is accepted by the system
	// and its handshake gets no answer.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	created := create(t, fmt.Sprintf(`{"kind": "websocket", "url": "ws://%s/frames", "timeout": 1}`, listener.Addr()))
	created.(*websocketsink.Sink).ReconnectInterval = 20 * time.Millisecond
	begin := time.Now()
	if err := created.Start(); err != nil {
		t.Fatalf("Start: %v, want the sink to start and keep trying", err)
	}
	defer created.Stop(context.Background()) // nolint: errcheck
	if took := time.Since(begin); took > 5*time.Second {
		t.Errorf("Start took %s with a destination that does not answer", took)
	}
	if err := created.Write(context.Background(), []byte("early"), nil); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Errorf("Write = %v, want it refused while there is no connection", err)
	}

	// the destination arrives
	messages := make(chan string, 1)
	upgrader := websocket.Upgrader{}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, message, err := conn.ReadMessage()
			if err != nil {
				return
			}
			messages <- string(message)
		}
	})}
	go server.Serve(listener) // nolint: errcheck
	defer server.Close()
	eventually(t, "the sink to be connected", created.(*websocketsink.Sink).Connected)
	if err := created.Write(context.Background(), []byte("now"), nil); err != nil {
		t.Fatal(err)
	}
	if got := <-messages; got != "now" {
		t.Errorf("Received %q", got)
	}
}

func TestWebSocketSinkGivesUpAWriteWhenAskedTo(t *testing.T) {
	// a destination that accepts the connection and never reads from it
	accepted := make(chan struct{})
	release := make(chan struct{})
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		close(accepted)
		<-release
	}))
	defer server.Close()
	defer close(release)
	created := create(t, fmt.Sprintf(`{"kind": "websocket", "url": %q, "timeout": 60}`, "ws"+strings.TrimPrefix(server.URL, "http")))
	if err := created.Start(); err != nil {
		t.Fatal(err)
	}
	defer created.Stop(context.Background()) // nolint: errcheck
	<-accepted
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	begin := time.Now()
	var err error
	// more than the buffers between the two ends hold
	for range 64 {
		if err = created.Write(ctx, bytes.Repeat([]byte("x"), 1<<20), nil); err != nil {
			break
		}
	}
	if err == nil || time.Since(begin) > 5*time.Second {
		t.Errorf("Writing to a destination that does not read: %v after %s, want it to give up when the context ends", err, time.Since(begin))
	}
}

func TestWebSocketSinkAnswersPings(t *testing.T) {
	pongs := make(chan string, 1)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		conn.SetPongHandler(func(data string) error {
			pongs <- data
			return nil
		})
		conn.WriteControl(websocket.PingMessage, []byte("alive?"), time.Now().Add(time.Second)) // nolint: errcheck
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()
	created := create(t, fmt.Sprintf(`{"kind": "websocket", "url": %q}`, "ws"+strings.TrimPrefix(server.URL, "http")))
	if err := created.Start(); err != nil {
		t.Fatal(err)
	}
	defer created.Stop(context.Background()) // nolint: errcheck
	// a destination that checks its clients would drop one that says nothing
	select {
	case data := <-pongs:
		if data != "alive?" {
			t.Errorf("Pong = %q", data)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("The sink did not answer the ping of its destination")
	}
}

func testJPEG(t *testing.T, width, height int) []byte {
	t.Helper()
	picture := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			picture.SetRGBA(x, y, color.RGBA{R: uint8(x * 3), G: uint8(y * 5), B: 128, A: 255})
		}
	}
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, picture, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}

// startRTSP starts an rtsp sink.
func startRTSP(t *testing.T, attributes string) sink.Sink {
	t.Helper()
	created := create(t, attributes)
	if err := created.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { created.Stop(context.Background()) }) // nolint: errcheck
	return created
}

// freeRTPPort returns an even UDP port that is free, together with the next
// one, at the time of the call.
func freeRTPPort(t *testing.T) int {
	t.Helper()
	for range 200 {
		first, err := net.ListenUDP("udp", &net.UDPAddr{})
		if err != nil {
			t.Fatal(err)
		}
		port := first.LocalAddr().(*net.UDPAddr).Port
		first.Close()
		if port%2 != 0 || port > 65534 {
			continue
		}
		pair := []*net.UDPConn{}
		for _, candidate := range []int{port, port + 1} {
			if conn, err := net.ListenUDP("udp", &net.UDPAddr{Port: candidate}); err == nil {
				pair = append(pair, conn)
			}
		}
		for _, conn := range pair {
			conn.Close()
		}
		if len(pair) == 2 {
			return port
		}
	}
	t.Skip("no free pair of UDP ports was found")
	return 0
}

// playRTSP reads the stream at url over TCP and gives every packet to onPacket.
func playRTSP(t *testing.T, url string, onPacket func(format.Format, *rtp.Packet)) *description.Session {
	t.Helper()
	parsed, err := base.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	protocol := gortsplib.ProtocolTCP
	client := &gortsplib.Client{Scheme: parsed.Scheme, Host: parsed.Host, Protocol: &protocol}
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	session, _, err := client.Describe(parsed)
	if err != nil {
		t.Fatalf("DESCRIBE %s: %v", url, err)
	}
	if err := client.SetupAll(session.BaseURL, session.Medias); err != nil {
		t.Fatal(err)
	}
	client.OnPacketRTPAny(func(_ *description.Media, forma format.Format, packet *rtp.Packet) { onPacket(forma, packet) })
	if _, err := client.Play(nil); err != nil {
		t.Fatal(err)
	}
	return session
}

func TestRTSPSinkServesFramesAsVideo(t *testing.T) {
	port := freePort(t)
	// over TCP only: the test client asks for TCP, and no UDP port is taken
	created := startRTSP(t, fmt.Sprintf(`{"kind": "rtsp", "port": %d, "path": "/processed", "type": "video", "rtp_port": 0}`, port))

	var mu sync.Mutex
	var frames [][]byte
	var times []uint32 // RTP time of each frame
	var decoder interface {
		Decode(*rtp.Packet) ([]byte, error)
	}
	session := playRTSP(t, fmt.Sprintf("rtsp://127.0.0.1:%d/processed", port), func(forma format.Format, packet *rtp.Packet) {
		mu.Lock()
		defer mu.Unlock()
		if decoder == nil {
			decoder, _ = forma.(*format.MJPEG).CreateDecoder()
		}
		if frame, err := decoder.Decode(packet); err == nil && frame != nil {
			frames = append(frames, frame)
			times = append(times, packet.Timestamp)
		}
	})
	if len(session.Medias) != 1 || session.Medias[0].Type != description.MediaTypeVideo {
		t.Fatalf("Unexpected session: %+v", session.Medias)
	}
	if _, isMJPEG := session.Medias[0].Formats[0].(*format.MJPEG); !isMJPEG {
		t.Fatalf("The format is %T, want MJPEG", session.Medias[0].Formats[0])
	}

	// a frame of a size RTP takes as it is, and one that has to be cropped to
	// a multiple of 8 in each direction
	for _, size := range [][4]int{{64, 48, 64, 48}, {86, 61, 80, 56}} {
		frame := testJPEG(t, size[0], size[1])
		eventually(t, fmt.Sprintf("a %d×%d frame", size[2], size[3]), func() bool {
			if err := created.Write(context.Background(), frame, map[string]any{"frame_num": 1}); err != nil {
				t.Fatal(err)
			}
			time.Sleep(20 * time.Millisecond)
			mu.Lock()
			defer mu.Unlock()
			if len(frames) == 0 {
				return false
			}
			picture, err := jpeg.Decode(bytes.NewReader(frames[len(frames)-1]))
			if err != nil {
				t.Fatalf("The client received what is not a JPEG: %v", err)
			}
			return picture.Bounds().Dx() == size[2] && picture.Bounds().Dy() == size[3]
		})
	}

	// Every frame has a later RTP time than the one before, at the pace the
	// frames were written on the 90 kHz clock of video: a player shows them
	// by that time, and shows nothing of a stream whose time stands still.
	mu.Lock()
	if len(times) < 2 {
		t.Fatalf("%d frames arrived", len(times))
	}
	for index := 1; index < len(times); index++ {
		// written 20 ms apart: 1800 ticks, give or take the scheduler
		if step := int32(times[index] - times[index-1]); step < 900 || step > 90000 {
			t.Errorf("Frame %d is %d ticks after the one before, want about 1800", index, step)
		}
	}
	mu.Unlock()

	// what is not a picture is refused, and so is anything after the stop
	if err := created.Write(context.Background(), []byte("not a jpeg"), nil); err == nil {
		t.Error("Expected a frame that is not a JPEG to be refused")
	}
	if err := created.Write(context.Background(), testJPEG(t, 4, 4), nil); err == nil {
		t.Error("Expected a frame smaller than 8×8 to be refused")
	}
	if err := created.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := created.Write(context.Background(), testJPEG(t, 64, 48), nil); err == nil {
		t.Error("Expected a write after the stop to be refused")
	}
}

func TestRTSPSinkServesSamplesAsAudio(t *testing.T) {
	port := freePort(t)
	created := startRTSP(t, fmt.Sprintf(`{"kind": "rtsp", "port": %d, "type": "audio", "sample_rate": 8000, "channels": 2, "rtp_port": 0}`, port))

	var mu sync.Mutex
	var samples []byte
	var times []uint32 // RTP time of each packet
	var sizes []int    // and the bytes it carries
	var decoder interface {
		Decode(*rtp.Packet) ([]byte, error)
	}
	session := playRTSP(t, fmt.Sprintf("rtsp://127.0.0.1:%d/stream", port), func(forma format.Format, packet *rtp.Packet) {
		mu.Lock()
		defer mu.Unlock()
		if decoder == nil {
			decoder, _ = forma.(*format.LPCM).CreateDecoder()
		}
		if decoded, err := decoder.Decode(packet); err == nil {
			samples = append(samples, decoded...)
			times = append(times, packet.Timestamp)
			sizes = append(sizes, len(decoded))
		}
	})
	audio, isLPCM := session.Medias[0].Formats[0].(*format.LPCM)
	if !isLPCM || audio.SampleRate != 8000 || audio.ChannelCount != 2 || audio.BitDepth != 16 {
		t.Fatalf("Unexpected format: %+v", session.Medias[0].Formats[0])
	}
	// More than fits one packet, in two answers. The function writes its
	// samples little-endian; on the wire they are in network byte order.
	written := bytes.Repeat([]byte{1, 2, 3, 4}, 1000)
	for range 2 {
		if err := created.Write(context.Background(), written, nil); err != nil {
			t.Fatal(err)
		}
	}
	// an answer that holds no sample is not an error
	if err := created.Write(context.Background(), []byte{1}, nil); err != nil {
		t.Errorf("Write of one byte: %v", err)
	}
	eventually(t, "the samples", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(samples) == 2*len(written)
	})
	mu.Lock()
	if want := bytes.Repeat([]byte{2, 1, 4, 3}, 2000); !bytes.Equal(samples, want) {
		t.Error("The client did not receive the samples that were written, in network byte order")
	}
	// the RTP time counts the samples, across packets and across answers:
	// two channels of two bytes make four bytes for each tick
	for index := 1; index < len(times); index++ {
		if step := times[index] - times[index-1]; step != uint32(sizes[index-1]/4) {
			t.Errorf("Packet %d is %d ticks after the one before, which carried %d bytes", index, step, sizes[index-1])
		}
	}
	mu.Unlock()

	// another path is not the stream
	parsed, _ := base.ParseURL(fmt.Sprintf("rtsp://127.0.0.1:%d/other", port))
	other := &gortsplib.Client{Scheme: "rtsp", Host: parsed.Host}
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, _, err := other.Describe(parsed); err == nil {
		t.Error("Expected DESCRIBE of another path to fail")
	}
}

func TestTwoRTSPSinksInOneGateway(t *testing.T) {
	// each on its own ports: the RTSP port, and the pair of UDP ports
	firstRTP, firstPort := freeRTPPort(t), freePort(t)
	first := startRTSP(t, fmt.Sprintf(`{"kind": "rtsp", "port": %d, "rtp_port": %d}`, firstPort, firstRTP))
	secondRTP := freeRTPPort(t)
	second := startRTSP(t, fmt.Sprintf(`{"kind": "rtsp", "port": %d, "rtp_port": %d, "path": "/second"}`, freePort(t), secondRTP))
	if err := second.Write(context.Background(), testJPEG(t, 64, 48), nil); err != nil {
		t.Errorf("Write to the second sink: %v", err)
	}

	// a third one on the UDP ports of the first does not start, and the
	// error names the attribute to change
	clash := create(t, fmt.Sprintf(`{"kind": "rtsp", "port": %d, "rtp_port": %d}`, freePort(t), firstRTP))
	err := clash.Start()
	if err == nil {
		clash.Stop(context.Background()) // nolint: errcheck
		t.Fatal("Two sinks started on the same UDP ports")
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("rtp_port %d", firstRTP)) {
		t.Errorf("Start = %v, want the error to name rtp_port", err)
	}

	// a client that asks for UDP, as players do by default, is served over it
	parsed, _ := base.ParseURL(fmt.Sprintf("rtsp://127.0.0.1:%d/stream", firstPort))
	protocol := gortsplib.ProtocolUDP
	client := &gortsplib.Client{Scheme: "rtsp", Host: parsed.Host, Protocol: &protocol}
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	session, _, err := client.Describe(parsed)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.SetupAll(session.BaseURL, session.Medias); err != nil {
		t.Fatalf("SETUP over UDP: %v", err)
	}
	var packets atomic.Int32
	client.OnPacketRTPAny(func(*description.Media, format.Format, *rtp.Packet) { packets.Add(1) })
	if _, err := client.Play(nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a packet over UDP", func() bool {
		if err := first.Write(context.Background(), testJPEG(t, 64, 48), nil); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
		return packets.Load() > 0
	})

	// and a sink without UDP refuses that transport, which a player answers
	// by asking for TCP
	tcpOnlyPort := freePort(t)
	startRTSP(t, fmt.Sprintf(`{"kind": "rtsp", "port": %d, "rtp_port": 0}`, tcpOnlyPort))
	parsed, _ = base.ParseURL(fmt.Sprintf("rtsp://127.0.0.1:%d/stream", tcpOnlyPort))
	udpOnly := &gortsplib.Client{Scheme: "rtsp", Host: parsed.Host, Protocol: &protocol}
	if err := udpOnly.Start(); err != nil {
		t.Fatal(err)
	}
	defer udpOnly.Close()
	session, _, err = udpOnly.Describe(parsed)
	if err != nil {
		t.Fatal(err)
	}
	if err := udpOnly.SetupAll(session.BaseURL, session.Medias); err == nil {
		t.Error("A sink without UDP ports accepted the UDP transport")
	}
}

func TestRTSPSinkFailsToStartOnATakenPort(t *testing.T) {
	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	created := create(t, fmt.Sprintf(`{"kind": "rtsp", "port": %d, "rtp_port": 0}`, listener.Addr().(*net.TCPAddr).Port))
	if err := created.Start(); err == nil {
		t.Error("Expected the start to fail: the port is taken")
	}
	if err := created.Stop(context.Background()); err != nil {
		t.Errorf("Stop of a sink that did not start: %v", err)
	}
	if err := created.Write(context.Background(), testJPEG(t, 64, 48), nil); err == nil {
		t.Error("Expected a write to a sink that did not start to be refused")
	}
}
