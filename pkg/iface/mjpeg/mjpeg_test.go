// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package mjpeg

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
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
	got := configuration(t, `{"kind": "mjpeg", "url": "http://camera:8080/stream"}`)
	if got.Name != "mjpeg" || got.URL != "http://camera:8080/stream" || got.ProcessingFactor != 1 || got.IdleTimeout != 30 || got.Sink != nil {
		t.Errorf("Defaults: %+v", got)
	}
	got = configuration(t, `{"kind": "mjpeg", "name": "gate", "url": "https://camera/stream", "processing_factor": 5,
		"sink": {"kind": "webhook", "url": "http://consumer/results"}}`)
	if got.Name != "gate" || got.ProcessingFactor != 5 || !strings.Contains(string(got.Sink), "webhook") {
		t.Errorf("Configuration: %+v", got)
	}
	for attributes, problem := range map[string]string{
		`{}`:                              "url is required",
		`{"url": "camera/stream"}`:        "must be an http or https URL",
		`{"url": "rtsp://camera/stream"}`: "must be an http or https URL",
		`{"url": "http://camera", "processing_factor": 0}`:   "processing_factor must be >= 1",
		`{"url": "http://camera", "idle_timeout": -1}`:       "idle_timeout must not be negative",
		`{"url": "http://camera", "processing_factor": "2"}`: "invalid mjpeg interface",
	} {
		_, err := NewConfiguration(func(target any) error { return json.Unmarshal([]byte(attributes), target) })
		if err == nil || !strings.Contains(err.Error(), problem) {
			t.Errorf("NewConfiguration(%s) = %v, want an error with %q", attributes, err, problem)
		}
	}
}

func TestExtractBoundary(t *testing.T) {
	for contentType, want := range map[string]string{
		"multipart/x-mixed-replace;boundary=myboundary":    "myboundary",
		"multipart/x-mixed-replace; boundary=frame":        "frame",
		"multipart/x-mixed-replace; boundary = myboundary": "myboundary",
		"multipart/x-mixed-replace":                        "",
		"image/jpeg":                                       "",
		"":                                                 "",
		`multipart/x-mixed-replace; boundary="frame"`:      "frame",
		// some sources put the dashes of the delimiter in the parameter
		"multipart/x-mixed-replace; boundary=--myboundary":   "myboundary",
		"multipart/x-mixed-replace;boundary=frame;charset=x": "frame",
		"multipart/x-mixed-replace; BOUNDARY=Frame":          "Frame",
	} {
		if got := extractBoundary(contentType); got != want {
			t.Errorf("extractBoundary(%q) = %q, want %q", contentType, got, want)
		}
	}
}

func TestContentLength(t *testing.T) {
	for value, want := range map[string]int{"1234": 1234, "0": 0} {
		if got, declared := contentLength(map[string]string{"content-length": value}); got != want || !declared {
			t.Errorf("contentLength(%q) = %d, %v", value, got, declared)
		}
	}
	for _, headers := range []map[string]string{{}, {"content-length": "abc"}, {"content-length": "-5"}, {"content-type": "image/jpeg"}} {
		if got, declared := contentLength(headers); declared {
			t.Errorf("contentLength(%v) = %d, declared", headers, got)
		}
	}
}

// part is one part of a multipart stream as a camera writes it.
func part(boundary string, frame []byte, withLength bool) string {
	var out strings.Builder
	out.WriteString("--" + boundary + "\r\nContent-Type: image/jpeg\r\n")
	if withLength {
		fmt.Fprintf(&out, "Content-Length: %d\r\n", len(frame))
	}
	out.WriteString("\r\n")
	out.Write(frame)
	out.WriteString("\r\n")
	return out.String()
}

func TestFrameReader(t *testing.T) {
	binary := []byte{0xff, 0xd8, '\n', '-', '-', 'x', '\r', '\n', 0, 0xff, 0xd9}
	for name, withLength := range map[string]bool{"with a length": true, "up to the boundary": false} {
		t.Run(name, func(t *testing.T) {
			stream := "a preamble a reader skips\r\n" +
				part("frame", []byte("first"), withLength) +
				part("frame", binary, withLength) +
				part("frame", nil, withLength) + // an empty part is no frame
				part("frame", []byte("last"), withLength) +
				"--frame--\r\n"
			reader := newFrameReader(strings.NewReader(stream), "frame", 1024)
			for _, want := range [][]byte{[]byte("first"), binary, []byte("last")} {
				frame, err := reader.next()
				if err != nil {
					t.Fatalf("next: %v", err)
				}
				if !bytes.Equal(frame, want) {
					t.Fatalf("Frame = %q, want %q", frame, want)
				}
			}
			if _, err := reader.next(); !errors.Is(err, io.EOF) {
				t.Errorf("After the last frame: %v, want the end of the stream", err)
			}
		})
	}
}

func TestFrameReaderTakesHeadersInAnyCase(t *testing.T) {
	stream := "--frame\r\ncontent-type: image/jpeg\r\nCONTENT-LENGTH: 3\r\nX-Timestamp: 1.5\r\n\r\nabc\r\n" +
		"--frame\nContent-length:4\n\nabcd\n--frame\r\n"
	reader := newFrameReader(strings.NewReader(stream), "frame", 1024)
	for _, want := range []string{"abc", "abcd"} {
		frame, err := reader.next()
		if err != nil || string(frame) != want {
			t.Fatalf("Frame = %q, %v, want %q", frame, err, want)
		}
	}
}

func TestFrameReaderBoundsAFrame(t *testing.T) {
	// a length no frame has
	reader := newFrameReader(strings.NewReader("--frame\r\nContent-Length: 999999999\r\n\r\nabc"), "frame", 1024)
	if _, err := reader.next(); !errors.Is(err, errFrameTooLarge) {
		t.Errorf("A declared length over the limit: %v", err)
	}
	// no length and no boundary: not memory without end
	endless := "--frame\r\nContent-Type: image/jpeg\r\n\r\n" + strings.Repeat("0123456789\n", 1000)
	reader = newFrameReader(strings.NewReader(endless), "frame", 1024)
	if _, err := reader.next(); !errors.Is(err, errFrameTooLarge) {
		t.Errorf("A frame without an end: %v", err)
	}
	// a frame cut short
	reader = newFrameReader(strings.NewReader("--frame\r\nContent-Length: 10\r\n\r\nabc"), "frame", 1024)
	if _, err := reader.next(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("A frame cut short: %v", err)
	}
	// what is not MJPEG at all, and has no line breaks: nothing is kept of it
	junk := &countingReader{remaining: 64 << 20}
	reader = newFrameReader(junk, "frame", 1024)
	if _, err := reader.next(); !errors.Is(err, io.EOF) {
		t.Errorf("A stream without a boundary: %v", err)
	}
	reader = newFrameReader(io.MultiReader(strings.NewReader("--frame\r\n\r\n"), &countingReader{remaining: 64 << 20}), "frame", 1024)
	if _, err := reader.next(); !errors.Is(err, errFrameTooLarge) {
		t.Errorf("A frame without an end and without a line break: %v", err)
	}
	reader = newFrameReader(io.MultiReader(strings.NewReader("--frame\r\nX-Long: "), &countingReader{remaining: 64 << 20}), "frame", 1024)
	if _, err := reader.next(); err == nil || !strings.Contains(err.Error(), "a header without end") {
		t.Errorf("A header without an end: %v", err)
	}
	// headers without end
	reader = newFrameReader(strings.NewReader("--frame\r\n"+strings.Repeat("X-A: b\r\n", 100)), "frame", 1024)
	if _, err := reader.next(); err == nil || !strings.Contains(err.Error(), "too many headers") {
		t.Errorf("Headers without end: %v", err)
	}
}

// camera serves frames as an MJPEG stream: those sent on its channel, to
// whoever is connected.
type camera struct {
	server      *httptest.Server
	frames      chan []byte
	contentType string
	withLength  bool
	connections atomic.Int32
	// hangUp ends the stream of the client that is connected
	hangUp chan struct{}
	status atomic.Int32
	auth   atomic.Value
}

func newCamera(t *testing.T) *camera {
	t.Helper()
	c := &camera{
		frames: make(chan []byte), hangUp: make(chan struct{}, 1),
		contentType: "multipart/x-mixed-replace; boundary=frame", withLength: true,
	}
	c.status.Store(http.StatusOK)
	c.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.connections.Add(1)
		user, password, _ := r.BasicAuth()
		c.auth.Store(user + ":" + password)
		if status := int(c.status.Load()); status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", c.contentType)
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		for {
			select {
			case frame := <-c.frames:
				io.WriteString(w, part("frame", frame, c.withLength)) // nolint: errcheck
				w.(http.Flusher).Flush()
			case <-c.hangUp:
				return
			case <-r.Context().Done():
				return
			}
		}
	}))
	t.Cleanup(c.server.Close)
	return c
}

func (c *camera) send(t *testing.T, frame string) {
	t.Helper()
	select {
	case c.frames <- []byte(frame):
	case <-time.After(5 * time.Second):
		t.Fatalf("Nobody read the frame %q", frame)
	}
}

func startInterface(t *testing.T, opts Options) *Server {
	t.Helper()
	server, err := New(opts)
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
	return server
}

func TestFramesBecomeEventsAndAnswersReachTheSink(t *testing.T) {
	source := newCamera(t)
	var mu sync.Mutex
	var posted []string
	consumer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		posted = append(posted, string(body))
		mu.Unlock()
	}))
	defer consumer.Close()

	recorder := &pipelinetest.Recorder{Answer: func(_ context.Context, ev *core.Event) (*core.Response, error) {
		return &core.Response{StatusCode: 200, Body: []byte("seen " + string(ev.Body))}, nil
	}}
	url := strings.Replace(source.server.URL, "http://", "http://viewer:secret@", 1) + "/stream"
	server := startInterface(t, Options{
		Configuration: configuration(t, fmt.Sprintf(`{"name": "gate", "url": %q, "sink": {"kind": "webhook", "url": %q}}`, url, consumer.URL)),
		Pipeline:      recorder.Pipeline(),
	})
	eventually(t, "the interface to connect", server.Connected)
	for _, frame := range []string{"frame-1", "frame-2", "frame-3"} {
		source.send(t, frame)
		eventually(t, "the answer to "+frame, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(posted) > 0 && posted[len(posted)-1] == "seen "+frame
		})
	}
	if got := strings.Join(posted, ","); got != "seen frame-1,seen frame-2,seen frame-3" {
		t.Errorf("The sink received %q", got)
	}
	if got := server.Frames(); got != 3 {
		t.Errorf("Frames() = %d", got)
	}
	if got := source.auth.Load(); got != "viewer:secret" {
		t.Errorf("The camera was given the credentials %q", got)
	}

	// what the function is given, without the password of the camera
	redacted := strings.Replace(source.server.URL, "http://", "http://viewer:xxxxx@", 1) + "/stream"
	events := recorder.Events()
	second := events[1]
	if second.Interface != "mjpeg" || second.Name != "gate" || second.ContentType != "image/jpeg" || string(second.Body) != "frame-2" ||
		second.Method != "" || second.URL != redacted || second.Path != redacted || len(second.ID) != 32 || second.Timestamp.IsZero() {
		t.Errorf("Unexpected event: %+v", second)
	}
	if second.Fields["frame_num"] != int64(2) || second.Fields["url"] != redacted {
		t.Errorf("Unexpected fields: %v", second.Fields)
	}
	if _, err := time.Parse(time.RFC3339Nano, fmt.Sprint(second.Fields["timestamp"])); err != nil {
		t.Errorf("The timestamp field is %v", second.Fields["timestamp"])
	}
	// the fields reach a worker as JSON
	if _, err := json.Marshal(second.Fields); err != nil {
		t.Errorf("The fields are not JSON: %v", err)
	}
	call := recorder.Calls()[0]
	if call.Interface != "mjpeg" || call.Name != "gate" || call.Operation != "process gate" {
		t.Errorf("Unexpected call: %+v", call)
	}
	for _, attribute := range call.Attributes {
		if strings.Contains(attribute.Value.Emit(), "secret") {
			t.Errorf("The password of the camera is in the telemetry: %v", attribute)
		}
	}
	if server.Addr() != redacted {
		t.Errorf("Addr() = %q", server.Addr())
	}
}

func TestProcessingFactorGivesOneFrameInN(t *testing.T) {
	source := newCamera(t)
	source.withLength = false
	recorder := &pipelinetest.Recorder{}
	server := startInterface(t, Options{
		Configuration: configuration(t, fmt.Sprintf(`{"url": %q, "processing_factor": 3}`, source.server.URL)),
		Pipeline:      recorder.Pipeline(),
	})
	for index := 1; index <= 9; index++ {
		source.send(t, fmt.Sprintf("frame-%d", index))
		eventually(t, "the frame to be read", func() bool { return server.Frames() >= int64(index-1) })
		// slower than the function: nothing is replaced
		time.Sleep(5 * time.Millisecond)
	}
	// a frame without a length is complete when the next one starts
	source.send(t, "the end")
	eventually(t, "three events", func() bool { return len(recorder.Events()) == 3 })
	var got []string
	for _, ev := range recorder.Events() {
		got = append(got, fmt.Sprintf("%s#%v", ev.Body, ev.Fields["frame_num"]))
	}
	if strings.Join(got, " ") != "frame-3#3 frame-6#6 frame-9#9" {
		t.Errorf("Events: %v", got)
	}
}

func TestTheInterfaceConnectsAgain(t *testing.T) {
	source := newCamera(t)
	source.status.Store(http.StatusServiceUnavailable)
	recorder := &pipelinetest.Recorder{}
	log := &syncWriter{}
	server := startInterface(t, Options{
		Configuration:     configuration(t, fmt.Sprintf(`{"url": %q}`, strings.Replace(source.server.URL, "http://", "http://viewer:secret@", 1))),
		Pipeline:          recorder.Pipeline(),
		ReconnectInterval: 10 * time.Millisecond,
		Logger:            slog.New(slog.NewTextHandler(log, nil)),
	})
	// a camera that is not ready does not fail the start: it is asked again
	eventually(t, "a second attempt", func() bool { return source.connections.Load() >= 2 })
	if server.Connected() {
		t.Error("Connected() with a camera that answers 503")
	}
	source.status.Store(http.StatusOK)
	eventually(t, "the interface to connect", server.Connected)
	source.send(t, "one")
	eventually(t, "the first event", func() bool { return len(recorder.Events()) == 1 })

	// the stream ends: the interface comes back, and the count of frames goes on
	before := source.connections.Load()
	source.hangUp <- struct{}{}
	eventually(t, "a new connection", func() bool { return source.connections.Load() > before && server.Connected() })
	source.send(t, "two")
	eventually(t, "the second event", func() bool { return len(recorder.Events()) == 2 })
	if second := recorder.Events()[1]; string(second.Body) != "two" || second.Fields["frame_num"] != int64(2) {
		t.Errorf("Unexpected event after the reconnection: %s %v", second.Body, second.Fields)
	}
	if text := log.String(); !strings.Contains(text, "connecting again") || strings.Contains(text, "secret") {
		t.Errorf("Unexpected log:\n%s", text)
	}
}

func TestAStreamThatStallsIsConnectedToAgain(t *testing.T) {
	// the camera keeps its connection open and stops sending
	source := newCamera(t)
	recorder := &pipelinetest.Recorder{}
	log := &syncWriter{}
	server := startInterface(t, Options{
		Configuration:     configuration(t, fmt.Sprintf(`{"url": %q}`, source.server.URL)),
		Pipeline:          recorder.Pipeline(),
		ReconnectInterval: 10 * time.Millisecond,
		IdleTimeout:       150 * time.Millisecond,
		Logger:            slog.New(slog.NewTextHandler(log, nil)),
	})
	eventually(t, "the interface to connect", server.Connected)
	// frames that keep coming keep the connection: each one starts the wait anew
	for index := range 5 {
		source.send(t, fmt.Sprint("frame ", index))
		time.Sleep(60 * time.Millisecond)
	}
	if got := source.connections.Load(); got != 1 {
		t.Fatalf("%d connections while frames were arriving every 60 ms", got)
	}
	// then nothing: the interface gives the stream up and comes back
	eventually(t, "a new connection", func() bool { return source.connections.Load() >= 2 })
	if text := log.String(); !strings.Contains(text, "no frame for 150ms") {
		t.Errorf("Unexpected log:\n%s", text)
	}
	eventually(t, "the interface to connect again", server.Connected)
	source.send(t, "after")
	eventually(t, "a frame of the new connection", func() bool {
		events := recorder.Events()
		return len(events) > 0 && string(events[len(events)-1].Body) == "after"
	})
}

func TestAStreamMayBeIdleForEverWhenAskedTo(t *testing.T) {
	source := newCamera(t)
	server := startInterface(t, Options{
		Configuration:     configuration(t, fmt.Sprintf(`{"url": %q, "idle_timeout": 0}`, source.server.URL)),
		Pipeline:          (&pipelinetest.Recorder{}).Pipeline(),
		ReconnectInterval: 10 * time.Millisecond,
	})
	eventually(t, "the interface to connect", server.Connected)
	time.Sleep(300 * time.Millisecond)
	if got := source.connections.Load(); got != 1 || !server.Connected() {
		t.Errorf("%d connections to a camera that may be silent", got)
	}
}

func TestAnUnreachableCameraIsTriedAgainAndItsPasswordNotLogged(t *testing.T) {
	log := &syncWriter{}
	// nothing listens on port 1
	server := startInterface(t, Options{
		Configuration:     configuration(t, `{"url": "http://viewer:secret@127.0.0.1:1/stream"}`),
		Pipeline:          (&pipelinetest.Recorder{}).Pipeline(),
		ReconnectInterval: 10 * time.Millisecond,
		Logger:            slog.New(slog.NewTextHandler(log, nil)),
	})
	eventually(t, "two attempts", func() bool { return strings.Count(log.String(), "connecting again") >= 2 })
	if server.Connected() {
		t.Error("Connected() without a camera")
	}
	if text := log.String(); strings.Contains(text, "secret") || !strings.Contains(text, "viewer:xxxxx@") {
		t.Errorf("Unexpected log:\n%s", text)
	}
}

func TestShutdownLetsTheFrameInFlightReachTheSink(t *testing.T) {
	source := newCamera(t)
	delivered := make(chan string, 4)
	consumer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		delivered <- string(body)
	}))
	defer consumer.Close()
	started, release := make(chan struct{}), make(chan struct{})
	recorder := &pipelinetest.Recorder{Answer: func(_ context.Context, ev *core.Event) (*core.Response, error) {
		close(started)
		<-release
		return &core.Response{StatusCode: 200, Body: ev.Body}, nil
	}}
	server, err := New(Options{
		Configuration: configuration(t, fmt.Sprintf(`{"url": %q, "sink": {"kind": "webhook", "url": %q}}`, source.server.URL, consumer.URL)),
		Pipeline:      recorder.Pipeline(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	source.send(t, "in flight")
	<-started
	stopped := make(chan struct{})
	go func() {
		server.Shutdown(context.Background()) // nolint: errcheck
		close(stopped)
	}()
	select {
	case <-stopped:
		t.Fatal("Shutdown returned while a frame was with the workload")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-stopped
	select {
	case body := <-delivered:
		if body != "in flight" {
			t.Errorf("The sink received %q", body)
		}
	default:
		t.Error("The answer to the frame in flight did not reach the sink before Shutdown returned")
	}
	if server.Connected() {
		t.Error("Connected() after the shutdown")
	}
}

func TestAnInterfaceThatCannotStartItsSinkDoesNotStart(t *testing.T) {
	taken := httptest.NewServer(http.NotFoundHandler())
	defer taken.Close()
	port := taken.Listener.Addr().String()[strings.LastIndex(taken.Listener.Addr().String(), ":")+1:]
	server, err := New(Options{
		Configuration: configuration(t, fmt.Sprintf(`{"url": "http://camera/stream", "sink": {"kind": "mjpeg", "port": %s}}`, port)),
		Pipeline:      (&pipelinetest.Recorder{}).Pipeline(),
	})
	if err != nil {
		t.Fatal(err)
	}
	// httptest listens on the loopback only: take the port on every address
	if err := server.Start(); err == nil {
		server.Shutdown(context.Background()) // nolint: errcheck
		t.Skip("the port could be taken twice on this machine")
	} else if !strings.Contains(err.Error(), "starting the sink") {
		t.Errorf("Start = %v", err)
	}

	// and a sink that does not exist is refused before anything starts
	if _, err := New(Options{
		Configuration: configuration(t, `{"url": "http://camera/stream", "sink": {"kind": "kafka"}}`),
		Pipeline:      (&pipelinetest.Recorder{}).Pipeline(),
	}); err == nil || !strings.Contains(err.Error(), `unknown kind "kafka"`) {
		t.Errorf("New = %v", err)
	}
	if _, err := New(Options{}); err == nil {
		t.Error("Expected an interface without configuration to be refused")
	}
}

// countingReader gives bytes without a line break among them.
type countingReader struct {
	remaining int
}

func (r *countingReader) Read(p []byte) (int, error) {
	if r.remaining == 0 {
		return 0, io.EOF
	}
	count := min(len(p), r.remaining)
	for index := range count {
		p[index] = 'x'
	}
	r.remaining -= count
	return count, nil
}

// syncWriter lets a test read a log that the interface writes.
type syncWriter struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buffer.Write(p)
}

func (w *syncWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buffer.String()
}
