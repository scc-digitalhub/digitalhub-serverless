// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package relay

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
)

// upstream is a workload that serves HTTP at a URL.
type upstream struct {
	base      *url.URL
	transport http.RoundTripper
}

func (u upstream) Invoke(context.Context, *core.Event) (*core.Response, error) {
	return nil, core.ErrUnsupported
}
func (u upstream) Ready(context.Context) error  { return nil }
func (u upstream) Close(context.Context) error  { return nil }
func (u upstream) Transport() http.RoundTripper { return u.transport }
func (u upstream) BaseURL() *url.URL            { return u.base }

// h2cOrPlain sends gRPC over HTTP/2 with prior knowledge, as the server
// workload does.
type h2cOrPlain struct{ plain, h2c http.RoundTripper }

func (t h2cOrPlain) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
		return t.h2c.RoundTrip(r)
	}
	return t.plain.RoundTrip(r)
}

func newUpstream(t *testing.T, address string) upstream {
	t.Helper()
	base, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	plain := &http.Transport{DisableCompression: true, ExpectContinueTimeout: time.Second}
	h2c := &http.Transport{DisableCompression: true, Protocols: protocols}
	t.Cleanup(plain.CloseIdleConnections)
	t.Cleanup(h2c.CloseIdleConnections)
	return upstream{base: base, transport: h2cOrPlain{plain: plain, h2c: h2c}}
}

type setup struct {
	URL   string
	relay *HTTP
	spans *tracetest.SpanRecorder
}

// relayTo puts a relay, with a real pipeline, in front of a handler.
func relayTo(t *testing.T, handler http.Handler, change func(*HTTPOptions, *pipeline.Options)) *setup {
	t.Helper()
	backend := httptest.NewServer(handler)
	t.Cleanup(backend.Close)
	return relayToAddress(t, backend.URL, change)
}

func relayToAddress(t *testing.T, address string, change func(*HTTPOptions, *pipeline.Options)) *setup {
	t.Helper()
	workload := newUpstream(t, address)
	spans := tracetest.NewSpanRecorder()
	pipelineOptions := pipeline.Options{
		QueueTimeout:   time.Second,
		TracerProvider: sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)),
	}
	options := HTTPOptions{Kind: "http", Name: "front", Address: "127.0.0.1:0", Upstream: workload}
	if change != nil {
		change(&options, &pipelineOptions)
	}
	gateway, err := pipeline.New(workload, pipelineOptions)
	if err != nil {
		t.Fatal(err)
	}
	calls := &counted{Pipeline: gateway}
	callsOf.Store(spans, calls)
	options.Pipeline = calls
	relay, err := NewHTTP(options)
	if err != nil {
		t.Fatal(err)
	}
	if err := relay.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		relay.Shutdown(ctx) // nolint: errcheck
	})
	return &setup{URL: "http://" + relay.Addr(), relay: relay, spans: spans}
}

// counted is a pipeline that counts the calls it was given, so that a test
// can wait for the span of each: a span ends after the answer of its call
// has reached the client.
type counted struct {
	pipeline.Pipeline
	started atomic.Int64
}

func (c *counted) Stream(ctx context.Context, call pipeline.Call, fn func(context.Context) (int, error)) error {
	c.started.Add(1)
	return c.Pipeline.Stream(ctx, call, fn)
}

// CaptureBody lets the pipeline behind the count capture the content of calls.
func (c *counted) CaptureBody(direction pipeline.Direction, contentType, contentEncoding string) *pipeline.Capture {
	if capturer, can := c.Pipeline.(pipeline.ContentCapturer); can {
		return capturer.CaptureBody(direction, contentType, contentEncoding)
	}
	return nil
}

// callsOf gives, for the recorder of the spans of a relay, the pipeline that
// counts its calls.
var callsOf sync.Map

func attributesOf(t *testing.T, spans *tracetest.SpanRecorder) map[string]string {
	t.Helper()
	// every call made so far has ended its span
	counter, _ := callsOf.Load(spans)
	calls := counter.(*counted)
	deadline := time.Now().Add(2 * time.Second)
	for (calls.started.Load() == 0 || int64(len(spans.Ended())) < calls.started.Load()) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	ended := spans.Ended()
	if len(ended) == 0 || int64(len(ended)) < calls.started.Load() {
		t.Fatalf("%d spans ended of %d calls", len(ended), calls.started.Load())
	}
	last := ended[len(ended)-1]
	found := map[string]string{"name": last.Name(), "status": last.Status().Code.String()}
	for _, kv := range last.Attributes() {
		found[string(kv.Key)] = kv.Value.Emit()
	}
	return found
}

func TestARequestReachesTheWorkloadAsItWasSent(t *testing.T) {
	var seen *http.Request
	var seenBody []byte
	s := relayTo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Clone(context.Background())
		seenBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/vnd.thing+json")
		w.Header().Add("Set-Cookie", "a=1")
		w.Header().Add("Set-Cookie", "b=2")
		w.Header().Set("X-Reply", "yes")
		w.WriteHeader(http.StatusTeapot)
		w.Write([]byte(`{"ok":true}`)) // nolint: errcheck
	}), nil)

	request, _ := http.NewRequest(http.MethodPatch, s.URL+"/items/a%2Fb;v=1?q=one+two&q=%zz&empty=", strings.NewReader("payload"))
	request.Host = "service.example:8443"
	request.Header.Set("Content-Type", "text/plain")
	request.Header.Set("Authorization", "Bearer secret")
	request.Header.Add("X-Multi", "one")
	request.Header.Add("X-Multi", "two")
	request.Header.Set("X-Forwarded-Proto", "https")
	request.Header.Set("X-Forwarded-For", "203.0.113.7")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)

	if response.StatusCode != http.StatusTeapot || string(body) != `{"ok":true}` {
		t.Errorf("The client got %d %q", response.StatusCode, body)
	}
	if response.Header.Get("Content-Type") != "application/vnd.thing+json" || response.Header.Get("X-Reply") != "yes" ||
		fmt.Sprint(response.Header.Values("Set-Cookie")) != "[a=1 b=2]" {
		t.Errorf("Headers of the answer: %v", response.Header)
	}
	if response.Header.Get(core.GatewayErrorHeader) != "" {
		t.Errorf("An answer of the workload carries %s", core.GatewayErrorHeader)
	}

	if seen.Method != http.MethodPatch || seen.URL.EscapedPath() != "/items/a%2Fb;v=1" || seen.URL.RawQuery != "q=one+two&q=%zz&empty=" {
		t.Errorf("The workload saw %s %s ? %s", seen.Method, seen.URL.EscapedPath(), seen.URL.RawQuery)
	}
	if string(seenBody) != "payload" || seen.Host != "service.example:8443" {
		t.Errorf("The workload saw the body %q for the host %q", seenBody, seen.Host)
	}
	if seen.Header.Get("Authorization") != "Bearer secret" || fmt.Sprint(seen.Header.Values("X-Multi")) != "[one two]" {
		t.Errorf("Headers the workload saw: %v", seen.Header)
	}
	// what a proxy before the gateway said stays, and the gateway adds its peer
	if seen.Header.Get("X-Forwarded-Proto") != "https" || seen.Header.Get("X-Forwarded-For") != "203.0.113.7, 127.0.0.1" {
		t.Errorf("Forwarded headers: %q %q", seen.Header.Get("X-Forwarded-Proto"), seen.Header.Get("X-Forwarded-For"))
	}
	// the workload can continue the trace of the gateway
	if !strings.HasPrefix(seen.Header.Get("Traceparent"), "00-") {
		t.Errorf("No trace context reached the workload: %v", seen.Header)
	}

	span := attributesOf(t, s.spans)
	if span["name"] != "PATCH" || span["http.response.status_code"] != "418" || span["url.path"] != "/items/a/b;v=1" || span["dh.interface"] != "http" {
		t.Errorf("Span: %v", span)
	}
	for name, value := range span {
		if strings.Contains(value, "secret") || strings.Contains(value, "one+two") {
			t.Errorf("The span says too much in %s: %s", name, value)
		}
	}
}

func TestAnAnswerIsRelayedAsItIsWritten(t *testing.T) {
	proceed := make(chan struct{})
	s := relayTo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := range 3 {
			fmt.Fprintf(w, "data: %d\n\n", i)
			w.(http.Flusher).Flush()
			<-proceed // the next event exists only once the client has this one
		}
	}), nil)
	response, err := http.Get(s.URL + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	reader := bufio.NewReader(response.Body)
	for i := range 3 {
		got := make(chan string, 1)
		go func() {
			line, _ := reader.ReadString('\n')
			reader.ReadString('\n') // nolint: errcheck
			got <- line
		}()
		select {
		case line := <-got:
			if line != fmt.Sprintf("data: %d\n", i) {
				t.Fatalf("Event %d is %q", i, line)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("Event %d did not reach the client while the workload waited", i)
		}
		proceed <- struct{}{}
	}
}

func TestARequestBodyIsNotHeldBack(t *testing.T) {
	first := make(chan string, 1)
	s := relayTo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buffer := make([]byte, 5)
		io.ReadFull(r.Body, buffer) // nolint: errcheck
		first <- string(buffer)
		rest, _ := io.ReadAll(r.Body)
		fmt.Fprintf(w, "%d", len(buffer)+len(rest))
	}), nil)
	reader, writer := io.Pipe()
	done := make(chan string, 1)
	go func() {
		response, err := http.Post(s.URL+"/upload", "application/octet-stream", reader)
		if err != nil {
			done <- err.Error()
			return
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		done <- string(body)
	}()
	writer.Write([]byte("begin")) // nolint: errcheck
	select {
	case got := <-first:
		if got != "begin" {
			t.Fatalf("The workload read %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("The workload did not get the first bytes while the client was still sending")
	}
	writer.Write(bytes.Repeat([]byte("x"), 1<<20)) // nolint: errcheck
	writer.Close()
	if got := <-done; got != fmt.Sprint(5+1<<20) {
		t.Errorf("The workload counted %s bytes", got)
	}
}

func TestAWorkloadMayAnswerWhileItStillReads(t *testing.T) {
	// a server that gives back what it is sent, as it is sent
	s := relayTo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NewResponseController(w).EnableFullDuplex() // nolint: errcheck
		io.Copy(w, r.Body)                               // nolint: errcheck
	}), nil)
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 4}}
	var wg sync.WaitGroup
	for _, size := range []int{1024, 300 << 10, 2 << 20} {
		body := bytes.Repeat([]byte("0123456789abcdef"), size/16)
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 25 {
					response, err := client.Post(s.URL+"/echo", "application/octet-stream", bytes.NewReader(body))
					if err != nil {
						t.Errorf("%d bytes: %v", size, err)
						return
					}
					echoed, err := io.ReadAll(response.Body)
					response.Body.Close()
					if err != nil || !bytes.Equal(echoed, body) {
						t.Errorf("%d bytes sent, %d came back, %v", size, len(echoed), err)
						return
					}
				}
			}()
		}
		wg.Wait()
	}
}

func TestAnUpgradedConnectionIsRelayed(t *testing.T) {
	upgrader := websocket.Upgrader{}
	s := relayTo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, http.Header{"X-Session": {"s1"}})
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			kind, message, err := conn.ReadMessage()
			if err != nil {
				return
			}
			conn.WriteMessage(kind, append([]byte("echo: "), message...)) // nolint: errcheck
		}
	}), nil)
	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(s.URL, "http")+"/v1/realtime?model=m", nil)
	if err != nil {
		t.Fatal(err)
	}
	if response.Header.Get("X-Session") != "s1" {
		t.Errorf("Headers of the upgrade: %v", response.Header)
	}
	for _, text := range []string{"one", "two"} {
		conn.WriteMessage(websocket.TextMessage, []byte(text)) // nolint: errcheck
		_, message, err := conn.ReadMessage()
		if err != nil || string(message) != "echo: "+text {
			t.Fatalf("Got %q, %v", message, err)
		}
	}

	// A shutdown waits for a connection that stays open, as it waits for a
	// request, and not for ever: when its time is over the connection is cut.
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	began := time.Now()
	stopped := make(chan error, 1)
	go func() { stopped <- s.relay.Shutdown(ctx) }()
	// while the shutdown waits, the session goes on
	time.Sleep(150 * time.Millisecond)
	conn.WriteMessage(websocket.TextMessage, []byte("still here")) // nolint: errcheck
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))          // nolint: errcheck
	if _, message, err := conn.ReadMessage(); err != nil || string(message) != "echo: still here" {
		t.Errorf("During the shutdown: %q, %v", message, err)
	}
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Error("The connection is still open after the shutdown")
	}
	if err := <-stopped; err == nil {
		t.Error("A shutdown that cut a connection says it went well")
	}
	if elapsed := time.Since(began); elapsed < 350*time.Millisecond || elapsed > 1500*time.Millisecond {
		t.Errorf("The connection was cut after %s of a shutdown of 400 ms", elapsed)
	}
	span := attributesOf(t, s.spans)
	if span["http.response.status_code"] != "101" {
		t.Errorf("Span: %v", span)
	}
}

func TestAShutdownEndsWhenTheLastUpgradedConnectionDoes(t *testing.T) {
	upgrader := websocket.Upgrader{}
	s := relayTo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		conn.ReadMessage() // nolint: errcheck
	}), nil)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(s.URL, "http")+"/session", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	began := time.Now()
	stopped := make(chan error, 1)
	go func() { stopped <- s.relay.Shutdown(ctx) }()
	time.Sleep(100 * time.Millisecond)
	conn.Close()
	select {
	case err := <-stopped:
		if err != nil || time.Since(began) > 2*time.Second {
			t.Errorf("The shutdown ended with %v after %s", err, time.Since(began))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("The shutdown goes on after the last connection ended")
	}
}

func TestAnUpgradeThatCannotBeCarriedOutIsTheGatewaysError(t *testing.T) {
	// the client asks for a WebSocket, and the workload switches to something else
	s := relayTo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, buffered, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		buffered.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n") // nolint: errcheck
		buffered.Flush()
	}), nil)
	request, _ := http.NewRequest(http.MethodGet, s.URL+"/v1/realtime", nil)
	request.Header.Set("Connection", "Upgrade")
	request.Header.Set("Upgrade", "websocket")
	request.Header.Set("Sec-WebSocket-Version", "13")
	request.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusBadGateway || response.Header.Get(core.GatewayErrorHeader) != "upstream" {
		t.Errorf("The client got %d %q", response.StatusCode, response.Header.Get(core.GatewayErrorHeader))
	}
	span := attributesOf(t, s.spans)
	if span["dh.gateway.error"] != "upstream" || span["http.response.status_code"] == "101" {
		t.Errorf("Span: %v", span)
	}
}

func TestABodyOverTheLimitIsTheClientsEvenAfterTheAnswerBegan(t *testing.T) {
	// a workload that answers at once and gives back what it reads
	s := relayTo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NewResponseController(w).EnableFullDuplex() // nolint: errcheck
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		io.Copy(w, r.Body) // nolint: errcheck
	}), func(options *HTTPOptions, _ *pipeline.Options) { options.MaxBodySize = 1024 })
	reader, writer := io.Pipe()
	go func() {
		for range 4 {
			writer.Write(make([]byte, 1000)) // nolint: errcheck
			time.Sleep(20 * time.Millisecond)
		}
		writer.Close()
	}()
	response, err := http.Post(s.URL+"/echo", "application/octet-stream", reader)
	if err == nil {
		_, err = io.ReadAll(response.Body)
		response.Body.Close()
	}
	if err == nil {
		t.Error("The client was given a whole answer to a body that was cut")
	}
	// the workload is not blamed for it
	span := attributesOf(t, s.spans)
	if span["dh.gateway.error"] != "too_large" {
		t.Errorf("Span: %v", span)
	}
}

func TestAnInterfaceHearsOfEveryCallAlsoThoseRefused(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 2)
	var mu sync.Mutex
	var results []Result
	s := relayTo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-release
	}), func(options *HTTPOptions, limits *pipeline.Options) {
		limits.MaxInFlight, limits.QueueTimeout = 1, 50*time.Millisecond
		options.Describe = func(*http.Request) Exchange {
			return Exchange{Operation: "chat", Done: func(_ context.Context, result Result) {
				mu.Lock()
				results = append(results, result)
				mu.Unlock()
			}}
		}
	})
	first := make(chan struct{})
	go func() {
		defer close(first)
		if response, err := http.Get(s.URL + "/held"); err == nil {
			response.Body.Close()
		}
	}()
	<-entered
	response, err := http.Get(s.URL + "/refused")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	close(release)
	<-first
	mu.Lock()
	defer mu.Unlock()
	if response.StatusCode != http.StatusServiceUnavailable || len(results) != 2 {
		t.Fatalf("Status %d, %d calls heard of", response.StatusCode, len(results))
	}
	// the refused one first: it never reached the workload
	if refused := results[0]; refused.Status != 0 || !errors.Is(refused.Err, core.ErrBusy) || refused.Duration <= 0 {
		t.Errorf("The refused call: %+v", refused)
	}
	if relayed := results[1]; relayed.Status != http.StatusOK || relayed.Err != nil {
		t.Errorf("The relayed call: %+v", relayed)
	}
}

func TestADefectOfAnInterfaceIsNotBlamedOnTheWorkload(t *testing.T) {
	var logged syncedBuffer
	s := relayTo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("fine")) }), // nolint: errcheck
		func(options *HTTPOptions, _ *pipeline.Options) {
			options.Logger = slog.New(slog.NewTextHandler(&logged, nil))
			options.Describe = func(*http.Request) Exchange {
				return Exchange{Response: func(*http.Response) pipeline.BodyObserver { panic("a bug in the interface") }}
			}
		})
	response, err := http.Get(s.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusInternalServerError || response.Header.Get(core.GatewayErrorHeader) != "" {
		t.Errorf("The client got %d %q", response.StatusCode, response.Header.Get(core.GatewayErrorHeader))
	}
	if span := attributesOf(t, s.spans); span["dh.gateway.error"] == "upstream" || span["status"] != "Error" {
		t.Errorf("Span: %v", span)
	}
	if text := logged.String(); !strings.Contains(text, "a bug in the interface") || !strings.Contains(text, "level=ERROR") {
		t.Errorf("Log: %s", text)
	}
}

// brokenObserver is an observer with a defect that shows when the body passes.
type brokenObserver struct{}

func (brokenObserver) Write([]byte)                     { panic("a bug that shows late") }
func (brokenObserver) Attributes() []attribute.KeyValue { return nil }

func TestADefectAfterTheAnswerBeganIsLoggedOnce(t *testing.T) {
	// what the server of net/http says of a handler that panics goes here
	var logged, standard syncedBuffer
	previous := log.Writer()
	log.SetOutput(&standard)
	t.Cleanup(func() { log.SetOutput(previous) })
	s := relayTo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("fine")) }), // nolint: errcheck
		func(options *HTTPOptions, _ *pipeline.Options) {
			options.Logger = slog.New(slog.NewTextHandler(&logged, nil))
			options.Describe = func(*http.Request) Exchange {
				return Exchange{Response: func(*http.Response) pipeline.BodyObserver { return brokenObserver{} }}
			}
		})
	// the head was on its way: the connection is cut, for the client not to
	// take what it has for the whole
	response, err := http.Get(s.URL + "/")
	if err == nil {
		_, err = io.ReadAll(response.Body)
		response.Body.Close()
	}
	if err == nil {
		t.Error("The answer that a defect cut came whole")
	}
	attributesOf(t, s.spans) // the call is over
	time.Sleep(50 * time.Millisecond)
	if text := logged.String(); strings.Count(text, "a bug that shows late") != 1 || !strings.Contains(text, "stack=") {
		t.Errorf("Log of the relay: %s", text)
	}
	if text := standard.String(); strings.Contains(text, "panic") {
		t.Errorf("The panic was logged again, without the stack of where it happened: %s", text)
	}
}

func TestAnUpgradeThatCannotBeTakenIsNotCounted(t *testing.T) {
	var counted []bool
	writer := &recorder{ResponseWriter: httptest.NewRecorder(), onHijack: func(taken bool) { counted = append(counted, taken) }}
	// a writer that cannot give its connection away
	if _, _, err := writer.Hijack(); err == nil || writer.hijacked {
		t.Fatalf("Hijack: %v, hijacked %v", err, writer.hijacked)
	}
	// counted before it is tried, for a shutdown that looks meanwhile, and
	// taken back when it fails
	if fmt.Sprint(counted) != "[true false]" {
		t.Errorf("Counted: %v", counted)
	}
}

// syncedBuffer is a buffer that a logger writes and a test reads.
type syncedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *syncedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *syncedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

func TestAHeaderMeantForOneHopIsNotCarriedOn(t *testing.T) {
	var seen http.Header
	s := relayTo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen = r.Header.Clone() }), nil)
	request, _ := http.NewRequest(http.MethodGet, s.URL+"/", nil)
	request.Header.Set("Connection", "X-Forwarded-Proto, x-forwarded-for, X-Hop")
	request.Header.Set("X-Forwarded-Proto", "https")
	request.Header.Set("X-Forwarded-For", "203.0.113.7")
	request.Header.Set("X-Forwarded-Host", "kept.example")
	request.Header.Set("X-Hop", "1")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if seen.Get("X-Forwarded-Proto") != "" || seen.Get("X-Hop") != "" || seen.Get("X-Forwarded-For") != "127.0.0.1" || seen.Get("X-Forwarded-Host") != "kept.example" {
		t.Errorf("The workload saw %v", seen)
	}
}

func TestAWorkloadThatIsNotThereIsTheGatewaysError(t *testing.T) {
	listener, _ := net.Listen("tcp", "127.0.0.1:0")
	address := "http://" + listener.Addr().String()
	listener.Close()
	s := relayToAddress(t, address, nil)
	response, err := http.Post(s.URL+"/v1/thing", "text/plain", strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusBadGateway || response.Header.Get(core.GatewayErrorHeader) != "upstream" || len(body) != 0 {
		t.Errorf("Got %d %q %q", response.StatusCode, response.Header.Get(core.GatewayErrorHeader), body)
	}
	span := attributesOf(t, s.spans)
	if span["dh.gateway.error"] != "upstream" || span["status"] != "Error" {
		t.Errorf("Span: %v", span)
	}

	// an interface may give the error the shape its clients expect
	shaped := relayToAddress(t, address, func(options *HTTPOptions, _ *pipeline.Options) {
		options.WriteError = func(w http.ResponseWriter, status int, reason, message string) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"reason":%q}`, reason)
		}
	})
	response, err = http.Get(shaped.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ = io.ReadAll(response.Body)
	if response.StatusCode != http.StatusBadGateway || string(body) != `{"reason":"upstream"}` || response.Header.Get(core.GatewayErrorHeader) != "upstream" {
		t.Errorf("Got %d %q", response.StatusCode, body)
	}
}

func TestAnAnswerCutShortIsCutForTheClientToo(t *testing.T) {
	s := relayTo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.Write([]byte("only the beginning")) // nolint: errcheck
		w.(http.Flusher).Flush()
		conn, _, _ := w.(http.Hijacker).Hijack()
		conn.Close()
	}), nil)
	response, err := http.Get(s.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err == nil {
		t.Errorf("The client took %q for the whole answer", body)
	}
	span := attributesOf(t, s.spans)
	if span["dh.gateway.error"] != "upstream" || span["http.response.status_code"] != "200" {
		t.Errorf("Span: %v", span)
	}
}

func TestAClientThatLeavesCancelsTheWorkload(t *testing.T) {
	cancelled := make(chan time.Duration, 1)
	started := make(chan struct{})
	s := relayTo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("data: first\n\n")) // nolint: errcheck
		w.(http.Flusher).Flush()
		close(started)
		began := time.Now()
		select {
		case <-r.Context().Done():
			cancelled <- time.Since(began)
		case <-time.After(5 * time.Second):
		}
	}), nil)
	ctx, cancel := context.WithCancel(context.Background())
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, s.URL+"/stream", nil)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	<-started
	cancel()
	select {
	case after := <-cancelled:
		if after > time.Second {
			t.Errorf("The workload was told after %s", after)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("The workload goes on generating for a client that left")
	}
	span := attributesOf(t, s.spans)
	if span["dh.gateway.error"] != "" {
		t.Errorf("A client that leaves is not an error of the gateway: %v", span)
	}
}

func TestABodyOverTheLimitIsRefused(t *testing.T) {
	var calls atomic.Int32
	s := relayTo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.Copy(io.Discard, r.Body) // nolint: errcheck
	}), func(options *HTTPOptions, _ *pipeline.Options) { options.MaxBodySize = 1024 })

	// a length that says so: the workload is not asked at all
	response, err := http.Post(s.URL+"/", "application/octet-stream", bytes.NewReader(make([]byte, 2000)))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusRequestEntityTooLarge || response.Header.Get(core.GatewayErrorHeader) != "too_large" || calls.Load() != 0 {
		t.Errorf("Got %d %q after %d calls", response.StatusCode, response.Header.Get(core.GatewayErrorHeader), calls.Load())
	}

	// no length: the body is counted as it passes
	response, err = http.Post(s.URL+"/", "application/octet-stream", io.MultiReader(bytes.NewReader(make([]byte, 2000))))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusRequestEntityTooLarge || response.Header.Get(core.GatewayErrorHeader) != "too_large" {
		t.Errorf("Got %d %q", response.StatusCode, response.Header.Get(core.GatewayErrorHeader))
	}

	// a body within the limit passes
	response, err = http.Post(s.URL+"/", "application/octet-stream", bytes.NewReader(make([]byte, 1024)))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Errorf("Got %d", response.StatusCode)
	}
}

func TestTheLimitsOfThePipelineApply(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 4)
	s := relayTo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}), func(_ *HTTPOptions, options *pipeline.Options) {
		options.MaxInFlight, options.QueueTimeout, options.Timeout = 1, 50*time.Millisecond, 400*time.Millisecond
	})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		// the call that holds the slot runs into the deadline
		response, err := http.Get(s.URL + "/slow")
		if err != nil {
			t.Error(err)
			return
		}
		response.Body.Close()
		if response.StatusCode != http.StatusGatewayTimeout || response.Header.Get(core.GatewayErrorHeader) != "timeout" {
			t.Errorf("The slow call got %d %q", response.StatusCode, response.Header.Get(core.GatewayErrorHeader))
		}
	}()
	<-entered
	response, err := http.Get(s.URL + "/second")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusServiceUnavailable || response.Header.Get(core.GatewayErrorHeader) != "busy" {
		t.Errorf("The second call got %d %q", response.StatusCode, response.Header.Get(core.GatewayErrorHeader))
	}
	wg.Wait()
	close(release)
}

func TestExpectContinueIsTheWorkloadsToAnswer(t *testing.T) {
	s := relayTo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/refuse" {
			// answered without reading: the client must not send the body
			w.WriteHeader(http.StatusForbidden)
			return
		}
		body, _ := io.ReadAll(r.Body)
		fmt.Fprintf(w, "%d", len(body))
	}), nil)
	address := strings.TrimPrefix(s.URL, "http://")
	exchange := func(path string) (interim, final string) {
		conn, err := net.Dial("tcp", address)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(3 * time.Second)) // nolint: errcheck
		fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: x\r\nContent-Length: 5\r\nExpect: 100-continue\r\n\r\n", path)
		reader := bufio.NewReader(conn)
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(line, " 100 ") {
			interim = strings.TrimSpace(line)
			reader.ReadString('\n')     // nolint: errcheck
			conn.Write([]byte("hello")) // nolint: errcheck
			line, _ = reader.ReadString('\n')
		}
		return interim, strings.TrimSpace(line)
	}
	if interim, final := exchange("/accept"); interim != "HTTP/1.1 100 Continue" || final != "HTTP/1.1 200 OK" {
		t.Errorf("Accepted: %q then %q", interim, final)
	}
	if interim, final := exchange("/refuse"); interim != "" || final != "HTTP/1.1 403 Forbidden" {
		t.Errorf("Refused: %q then %q", interim, final)
	}
}

func TestTrailersAreRelayed(t *testing.T) {
	s := relayTo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Trailer", "X-Checksum")
		w.Write([]byte("body")) // nolint: errcheck
		w.Header().Set("X-Checksum", "abc")
		w.Header().Set(http.TrailerPrefix+"X-Late", "unannounced")
	}), nil)
	response, err := http.Get(s.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	io.Copy(io.Discard, response.Body) // nolint: errcheck
	if response.Trailer.Get("X-Checksum") != "abc" || response.Trailer.Get("X-Late") != "unannounced" {
		t.Errorf("Trailers: %v", response.Trailer)
	}
}

func TestGRPCPassesThroughTheHTTPRelay(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	backend := grpc.NewServer()
	healthServer := health.NewServer()
	healthServer.SetServingStatus("model", healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(backend, healthServer)
	go backend.Serve(listener) // nolint: errcheck
	t.Cleanup(backend.Stop)

	s := relayToAddress(t, "http://"+listener.Addr().String(), nil)
	conn, err := grpc.NewClient("passthrough:///"+strings.TrimPrefix(s.URL, "http://"), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := healthpb.NewHealthClient(conn)
	answer, err := client.Check(ctx, &healthpb.HealthCheckRequest{Service: "model"})
	if err != nil || answer.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("Check: %v, %v", answer, err)
	}
	// an error of the workload comes back as the workload gave it, in the trailers
	if _, err := client.Check(ctx, &healthpb.HealthCheckRequest{Service: "unknown"}); err == nil || !strings.Contains(err.Error(), "NotFound") {
		t.Errorf("An unknown service: %v", err)
	}
	// a stream stays open and delivers as the workload sends
	stream, err := client.Watch(ctx, &healthpb.HealthCheckRequest{Service: "model"})
	if err != nil {
		t.Fatal(err)
	}
	if first, err := stream.Recv(); err != nil || first.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("Watch: %v, %v", first, err)
	}
	healthServer.SetServingStatus("model", healthpb.HealthCheckResponse_NOT_SERVING)
	if second, err := stream.Recv(); err != nil || second.GetStatus() != healthpb.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("Watch after a change: %v, %v", second, err)
	}
}

// counter is an observer that counts what it is shown.
type counter struct {
	mu    sync.Mutex
	bytes int
	name  string
}

func (c *counter) Write(p []byte) {
	c.mu.Lock()
	c.bytes += len(p)
	c.mu.Unlock()
}

func (c *counter) Attributes() []attribute.KeyValue {
	c.mu.Lock()
	defer c.mu.Unlock()
	return []attribute.KeyValue{attribute.Int(c.name, c.bytes)}
}

func TestAnInterfaceObservesWhatIsRelayed(t *testing.T) {
	var result Result
	var headSeen string
	done := make(chan struct{})
	s := relayTo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // nolint: errcheck
		w.Header().Set("Content-Type", "application/json")
		w.Write(bytes.Repeat([]byte("r"), 3000)) // nolint: errcheck
	}), func(options *HTTPOptions, _ *pipeline.Options) {
		options.Describe = func(r *http.Request) Exchange {
			return Exchange{
				Operation:       "chat",
				Attributes:      []attribute.KeyValue{attribute.String("test.route", r.URL.Path)},
				RequestObserver: &counter{name: "test.request.bytes"},
				Response: func(response *http.Response) pipeline.BodyObserver {
					headSeen = response.Header.Get("Content-Type")
					return &counter{name: "test.response.bytes"}
				},
				Done: func(_ context.Context, r Result) {
					result = r
					close(done)
				},
			}
		}
	})
	response, err := http.Post(s.URL+"/v1/chat/completions", "application/json", bytes.NewReader(make([]byte, 1234)))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, response.Body) // nolint: errcheck
	response.Body.Close()
	<-done
	if headSeen != "application/json" || result.Status != 200 || result.Err != nil || result.RequestBytes != 1234 || result.ResponseBytes != 3000 {
		t.Errorf("Result %+v, content type %q", result, headSeen)
	}
	span := attributesOf(t, s.spans)
	if span["name"] != "chat" || span["test.route"] != "/v1/chat/completions" || span["test.request.bytes"] != "1234" || span["test.response.bytes"] != "3000" {
		t.Errorf("Span: %v", span)
	}
}

func TestTheContentOfARelayedCallIsCapturedWhenAsked(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // nolint: errcheck
		switch r.URL.Path {
		case "/events":
			w.Header().Set("Content-Type", "text/event-stream")
			for index := range 3 {
				fmt.Fprintf(w, "data: event %d\n\n", index)
				w.(http.Flusher).Flush()
			}
		case "/compressed":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			w.Write([]byte("\x1f\x8b not readable")) // nolint: errcheck
		default:
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"answer": "a long answer that goes on"}`)) // nolint: errcheck
		}
	})
	// not unless asked
	off := relayTo(t, handler, nil)
	response, err := http.Post(off.URL+"/", "application/json", strings.NewReader(`{"question": "secret"}`))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, response.Body) // nolint: errcheck
	response.Body.Close()
	for name, value := range attributesOf(t, off.spans) {
		if strings.Contains(name, ".body") || strings.Contains(value, "secret") {
			t.Errorf("Without content capture the span has %s=%s", name, value)
		}
	}

	s := relayTo(t, handler, func(_ *HTTPOptions, options *pipeline.Options) {
		options.ContentCapture, options.ContentMaxBytes = true, 24
	})
	exchange := func(path, contentType, body string) map[string]string {
		request, _ := http.NewRequest(http.MethodPost, s.URL+path, strings.NewReader(body))
		request.Header.Set("Content-Type", contentType)
		request.Header.Set("Authorization", "Bearer sk-secret")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, response.Body) // nolint: errcheck
		response.Body.Close()
		return attributesOf(t, s.spans)
	}
	span := exchange("/", "application/json", `{"question": "what is the meaning of it all"}`)
	if span["dh.request.body"] != `{"question": "what is th` || span["dh.request.body.truncated"] != "true" || span["dh.request.body.size"] != "45" ||
		span["dh.response.body"] != `{"answer": "a long answe` || span["dh.response.content_type"] != "application/json" {
		t.Errorf("Span: %v", span)
	}
	for name, value := range span {
		if strings.Contains(value, "sk-secret") {
			t.Errorf("The span has the credential of the request in %s", name)
		}
	}
	// a stream is captured from its beginning, as it passes
	if span := exchange("/events", "text/plain", "go"); span["dh.response.body"] != "data: event 0\n\ndata: eve" || span["dh.response.body.size"] != "45" || span["dh.request.body"] != "go" {
		t.Errorf("Span of a stream: %v", span)
	}
	// what is not text is counted: an upload, a compressed answer
	if span := exchange("/compressed", "application/octet-stream", "\x00\x01 bytes"); span["dh.request.body.omitted"] != "binary" || span["dh.request.body.size"] != "8" ||
		span["dh.response.body.omitted"] != "compressed" || span["dh.request.body"] != "" || span["dh.response.body"] != "" {
		t.Errorf("Span of what is not text: %v", span)
	}
	// a request without a body has none to speak of
	response, err = http.Get(s.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, response.Body) // nolint: errcheck
	response.Body.Close()
	if span := attributesOf(t, s.spans); span["dh.request.body.size"] != "" || span["dh.response.body"] == "" {
		t.Errorf("Span of a GET: %v", span)
	}
}

func TestARelayNeedsAWorkloadThatServesHTTP(t *testing.T) {
	_, err := NewHTTP(HTTPOptions{Kind: "openai", Name: "llm", Upstream: upstream{}})
	if err == nil || !strings.Contains(err.Error(), "workload.http") {
		t.Errorf("Got %v", err)
	}
	if !errors.Is(core.ErrUnsupported, core.ErrUnsupported) {
		t.Fatal()
	}
}
