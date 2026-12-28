// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package openai

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/openai/openaitest"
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

type setup struct {
	t       *testing.T
	Direct  string // the mock itself
	URL     string // the mock through the gateway
	mock    *openaitest.Mock
	spans   *tracetest.SpanRecorder
	calls   *counted
	metrics *sdkmetric.ManualReader
}

func serve(t *testing.T, change func(*Options, *pipeline.Options)) *setup {
	t.Helper()
	mock := openaitest.New("mock-model", "other-model")
	backend := httptest.NewServer(mock)
	t.Cleanup(backend.Close)
	return serveAt(t, backend.URL, mock, change)
}

func serveAt(t *testing.T, address string, mock *openaitest.Mock, change func(*Options, *pipeline.Options)) *setup {
	t.Helper()
	base, _ := url.Parse(address)
	transport := &http.Transport{DisableCompression: true}
	t.Cleanup(transport.CloseIdleConnections)
	workload := upstream{base: base, transport: transport}
	spans := tracetest.NewSpanRecorder()
	metrics := sdkmetric.NewManualReader()
	meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(metrics))
	pipelineOptions := pipeline.Options{
		QueueTimeout:   time.Second,
		TracerProvider: sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)),
		MeterProvider:  meters,
	}
	options := Options{Name: "llm", Address: "127.0.0.1:0", Upstream: workload, MeterProvider: meters}
	if change != nil {
		change(&options, &pipelineOptions)
	}
	gateway, err := pipeline.New(workload, pipelineOptions)
	if err != nil {
		t.Fatal(err)
	}
	calls := &counted{Pipeline: gateway}
	options.Pipeline = calls
	server, err := New(options)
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
	return &setup{t: t, Direct: address, URL: "http://" + server.Addr(), mock: mock, spans: spans, calls: calls, metrics: metrics}
}

// post sends a JSON request and returns the status, the headers and the body.
func post(t *testing.T, target string, body any, headers ...string) (int, http.Header, string) {
	t.Helper()
	var payload []byte
	switch typed := body.(type) {
	case string:
		payload = []byte(typed)
	case []byte:
		payload = typed
	default:
		payload, _ = json.Marshal(body)
	}
	request, _ := http.NewRequest(http.MethodPost, target, bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer sk-secret-key")
	for index := 0; index+1 < len(headers); index += 2 {
		request.Header.Set(headers[index], headers[index+1])
	}
	response, err := (&http.Client{Transport: &http.Transport{DisableCompression: true}}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	answer, _ := io.ReadAll(response.Body)
	return response.StatusCode, response.Header, string(answer)
}

// span returns the last span ended, as its name, its status and its
// attributes.
func (s *setup) span() map[string]string {
	s.t.Helper()
	// every call made so far has ended its span
	deadline := time.Now().Add(2 * time.Second)
	for (s.calls.started.Load() == 0 || int64(len(s.spans.Ended())) < s.calls.started.Load()) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	ended := s.spans.Ended()
	if len(ended) == 0 || int64(len(ended)) < s.calls.started.Load() {
		s.t.Fatalf("%d spans ended of %d calls", len(ended), s.calls.started.Load())
	}
	last := ended[len(ended)-1]
	found := map[string]string{"name": last.Name(), "status": last.Status().Code.String()}
	for _, kv := range last.Attributes() {
		found[string(kv.Key)] = kv.Value.Emit()
	}
	return found
}

// points returns the data points of a histogram or a counter as
// "attributes → count/sum".
func (s *setup) points(name string) map[string]string {
	s.t.Helper()
	var collected metricdata.ResourceMetrics
	if err := s.metrics.Collect(context.Background(), &collected); err != nil {
		s.t.Fatal(err)
	}
	label := func(set attribute.Set) string {
		var parts []string
		for _, kv := range set.ToSlice() {
			parts = append(parts, string(kv.Key)+"="+kv.Value.Emit())
		}
		return strings.Join(parts, ",")
	}
	found := map[string]string{}
	for _, scope := range collected.ScopeMetrics {
		for _, current := range scope.Metrics {
			if current.Name != name {
				continue
			}
			switch data := current.Data.(type) {
			case metricdata.Histogram[float64]:
				for _, point := range data.DataPoints {
					found[label(point.Attributes)] = fmt.Sprintf("%d", point.Count)
				}
			case metricdata.Histogram[int64]:
				for _, point := range data.DataPoints {
					found[label(point.Attributes)] = fmt.Sprintf("%d/%d", point.Count, point.Sum)
				}
			case metricdata.Sum[int64]:
				for _, point := range data.DataPoints {
					found[label(point.Attributes)] = fmt.Sprintf("%d", point.Value)
				}
			}
		}
	}
	return found
}

func chat(model string, stream, usage bool, content any) map[string]any {
	request := map[string]any{
		"messages":    []any{map[string]any{"role": "user", "content": content}},
		"temperature": 0.5, "max_tokens": 5, "model": model,
	}
	if stream {
		request["stream"] = true
		if usage {
			request["stream_options"] = map[string]any{"include_usage": true}
		}
	}
	return request
}

func TestAChatIsRelayedAndRead(t *testing.T) {
	s := serve(t, nil)
	request := chat("mock-model", false, false, "three words here")
	directStatus, directHeaders, direct := post(t, s.Direct+"/v1/chat/completions", request)
	status, headers, relayed := post(t, s.URL+"/v1/chat/completions", request)
	if status != directStatus || relayed != direct || headers.Get("Content-Type") != directHeaders.Get("Content-Type") ||
		headers.Get("Content-Length") != directHeaders.Get("Content-Length") {
		t.Errorf("Through the gateway: %d %q\ndirectly: %d %q", status, relayed, directStatus, direct)
	}
	if !strings.Contains(relayed, `"content":"t0 t1 t2 t3 t4"`) {
		t.Errorf("The answer: %s", relayed)
	}
	// the key of the client reached the server
	if got := s.mock.Stats().LastHeaders.Get("Authorization"); got != "Bearer sk-secret-key" {
		t.Errorf("Authorization at the server: %q", got)
	}

	span := s.span()
	want := map[string]string{
		"name": "chat mock-model", "gen_ai.operation.name": "chat", "gen_ai.request.model": "mock-model", "gen_ai.response.model": "mock-model",
		"gen_ai.request.temperature": "0.5", "gen_ai.request.max_tokens": "5",
		"gen_ai.response.finish_reasons": `["stop"]`, "gen_ai.usage.input_tokens": "3", "gen_ai.usage.output_tokens": "5",
		"http.response.status_code": "200", "dh.interface": "openai", "dh.interface.name": "llm", "url.path": "/v1/chat/completions",
	}
	for name, value := range want {
		if span[name] != value {
			t.Errorf("Span attribute %s is %q, want %q", name, span[name], value)
		}
	}
	if !strings.HasPrefix(span["gen_ai.response.id"], "mock-chat-") {
		t.Errorf("Response id: %q", span["gen_ai.response.id"])
	}
	if _, set := span["gen_ai.request.stream"]; set {
		t.Error("A request that does not say whether it streams has gen_ai.request.stream")
	}
	// nothing of the request beyond what the conventions name: no key, no prompt
	for name, value := range span {
		if strings.Contains(value, "secret") || strings.Contains(value, "three words") {
			t.Errorf("The span says too much in %s: %s", name, value)
		}
	}

	if got := s.points("gen_ai.server.request.duration"); got["gen_ai.operation.name=chat,gen_ai.response.model=mock-model"] != "1" {
		t.Errorf("Duration: %v", got)
	}
	tokens := s.points("gen_ai.client.token.usage")
	if tokens["gen_ai.operation.name=chat,gen_ai.response.model=mock-model,gen_ai.token.type=input"] != "1/3" ||
		tokens["gen_ai.operation.name=chat,gen_ai.response.model=mock-model,gen_ai.token.type=output"] != "1/5" {
		t.Errorf("Token usage: %v", tokens)
	}
	if got := s.points("gen_ai.server.time_to_first_token"); len(got) != 0 {
		t.Errorf("An answer that is not a stream has a time to first token: %v", got)
	}
}

func TestAStreamIsRelayedAndRead(t *testing.T) {
	s := serve(t, nil)
	for _, c := range []struct {
		path, operation string
		usage           bool
	}{
		{"/v1/chat/completions", "chat", true},
		{"/v1/chat/completions", "chat", false},
		{"/v1/completions", "text_completion", true},
		{"/openai/v1/responses", "responses", true},
	} {
		request := chat("mock-model", true, c.usage, "one two")
		if c.operation != "chat" {
			delete(request, "messages")
			request["prompt"], request["input"] = "one two", "one two"
			if c.operation == "responses" {
				delete(request, "prompt")
			} else {
				delete(request, "input")
			}
		}
		_, _, direct := post(t, s.Direct+c.path, request, "X-Mock-Interval", "5ms")
		status, headers, relayed := post(t, s.URL+c.path, request, "X-Mock-Interval", "5ms")
		if status != 200 || relayed != direct || headers.Get("Content-Type") != "text/event-stream" {
			t.Fatalf("%s: through the gateway %d %q, directly %q", c.path, status, relayed, direct)
		}
		span := s.span()
		if span["name"] != c.operation+" mock-model" || span["gen_ai.request.stream"] != "true" || span["gen_ai.response.model"] != "mock-model" || span["gen_ai.response.id"] == "" {
			t.Errorf("%s: span %v", c.path, span)
		}
		if span["gen_ai.response.time_to_first_chunk"] == "" {
			t.Errorf("%s: no time to first chunk: %v", c.path, span)
		}
		if c.operation != "responses" && span["gen_ai.response.finish_reasons"] == "" {
			t.Errorf("%s: no finish reason: %v", c.path, span)
		}
		// a stream says how many tokens it used only when the client asked
		switch {
		case c.usage && (span["gen_ai.usage.input_tokens"] != "2" || span["gen_ai.usage.output_tokens"] != "5"):
			t.Errorf("%s: usage %q and %q", c.path, span["gen_ai.usage.input_tokens"], span["gen_ai.usage.output_tokens"])
		case !c.usage && span["gen_ai.usage.output_tokens"] != "":
			t.Errorf("%s: a usage the stream did not carry: %v", c.path, span)
		}
	}
	first := s.points("gen_ai.server.time_to_first_token")
	if first["gen_ai.operation.name=chat,gen_ai.response.model=mock-model"] != "2" || first["gen_ai.operation.name=responses,gen_ai.response.model=mock-model"] != "1" {
		t.Errorf("Time to first token: %v", first)
	}
	// time per token needs the count of tokens: one chat stream had it
	perToken := s.points("gen_ai.server.time_per_output_token")
	if perToken["gen_ai.operation.name=chat,gen_ai.response.model=mock-model"] != "1" {
		t.Errorf("Time per output token: %v", perToken)
	}
}

func TestTheFirstTokenIsNotHeldBack(t *testing.T) {
	s := serve(t, nil)
	body, _ := json.Marshal(chat("mock-model", true, false, "hi"))
	request, _ := http.NewRequest(http.MethodPost, s.URL+"/v1/chat/completions", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Mock-Interval", "300ms")
	began := time.Now()
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	buffer := make([]byte, 4096)
	if _, err := response.Body.Read(buffer); err != nil {
		t.Fatal(err)
	}
	// the stream lasts 1.2 s: its beginning is there long before
	if elapsed := time.Since(began); elapsed > 250*time.Millisecond {
		t.Errorf("The first event came after %s", elapsed)
	}
}

func TestOtherOperationsAreRead(t *testing.T) {
	s := serve(t, nil)

	// embeddings: a usage with input tokens only
	status, _, body := post(t, s.URL+"/v1/embeddings", map[string]any{"model": "mock-model", "input": []string{"a b", "c"}})
	span := s.span()
	if status != 200 || span["name"] != "embeddings mock-model" || span["gen_ai.usage.input_tokens"] != "3" || span["gen_ai.usage.output_tokens"] != "" {
		t.Errorf("Embeddings: %d %.80s, span %v", status, body, span)
	}

	// a transcription: the model is a field of a form, after the audio
	contentType, upload := form(t, [3]string{"file", "speech.wav", strings.Repeat("a", 300000)}, [3]string{"model", "", "other-model"})
	request, _ := http.NewRequest(http.MethodPost, s.URL+"/v1/audio/transcriptions", bytes.NewReader(upload))
	request.Header.Set("Content-Type", contentType)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	answer, _ := io.ReadAll(response.Body)
	response.Body.Close()
	span = s.span()
	if string(answer) != `{"text":"300000 bytes of audio"}` || span["name"] != "audio/transcriptions" || span["gen_ai.request.model"] != "other-model" {
		t.Errorf("Transcription: %s, span %v", answer, span)
	}

	// speech: audio comes back, and the time of its first byte is noted
	status, headers, audio := post(t, s.URL+"/v1/audio/speech", map[string]any{"model": "mock-model", "input": "say this", "voice": "v"})
	span = s.span()
	if status != 200 || headers.Get("Content-Type") != "audio/wav" || len(audio) != 16016 || span["gen_ai.request.model"] != "mock-model" || span["gen_ai.response.time_to_first_chunk"] == "" {
		t.Errorf("Speech: %d, %d bytes, span %v", status, len(audio), span)
	}

	// images: asked for in JSON, and sent for an edit as files of a form
	status, _, body = post(t, s.URL+"/v1/images/generations", map[string]any{"prompt": "a red square", "n": 2, "model": "other-model"})
	span = s.span()
	if status != 200 || strings.Count(body, `"b64_json"`) != 2 || span["name"] != "images/generations" || span["gen_ai.request.model"] != "other-model" {
		t.Errorf("Image generation: %d %.120s, span %v", status, body, span)
	}
	contentType, upload = form(t, [3]string{"image", "one.png", strings.Repeat("p", 200000)}, [3]string{"image", "two.png", "pp"},
		[3]string{"prompt", "", "make it blue"}, [3]string{"model", "", "mock-model"})
	request, _ = http.NewRequest(http.MethodPost, s.URL+"/v1/images/edits", bytes.NewReader(upload))
	request.Header.Set("Content-Type", contentType)
	response, err = http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	answer, _ = io.ReadAll(response.Body)
	response.Body.Close()
	span = s.span()
	var edited struct {
		Data []struct {
			Image []byte `json:"b64_json"`
		} `json:"data"`
	}
	json.Unmarshal(answer, &edited) // nolint: errcheck
	if len(edited.Data) != 1 || !strings.HasSuffix(string(edited.Data[0].Image), "200002 bytes of 2 images, a mask of 0 bytes, edited as: make it blue") ||
		span["name"] != "images/edits" || span["gen_ai.request.model"] != "mock-model" {
		t.Errorf("Image edit: %s, span %v", answer, span)
	}

	// an endpoint the gateway does not know is relayed as plain HTTP
	status, _, body = post(t, s.URL+"/v1/some/new/endpoint?beta=1", `{"model":"mock-model","anything":true}`)
	span = s.span()
	if status != 200 || !strings.Contains(body, `"path":"/v1/some/new/endpoint","query":"beta=1"`) || !strings.Contains(body, `"body_bytes":38`) {
		t.Errorf("An unknown endpoint: %d %s", status, body)
	}
	if span["name"] != "POST" || span["gen_ai.operation.name"] != "" || span["gen_ai.request.model"] != "" {
		t.Errorf("An unknown endpoint has the span %v", span)
	}

	// the list of models is the server's to answer
	response, err = http.Get(s.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	answer, _ = io.ReadAll(response.Body)
	response.Body.Close()
	if !strings.Contains(string(answer), `"id":"other-model"`) || s.span()["name"] != "GET" {
		t.Errorf("Models: %s", answer)
	}
}

func TestTheRealtimeAPIIsRelayed(t *testing.T) {
	s := serve(t, nil)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(s.URL, "http")+"/v1/realtime?model=mock-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, created, _ := conn.ReadMessage()
	conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`)) // nolint: errcheck
	_, done, err := conn.ReadMessage()
	if err != nil || !strings.Contains(string(created), "session.created") || string(done) != `{"echo":{"type":"response.create"},"type":"response.done"}`+"\n" {
		t.Errorf("Got %q then %q, %v", created, done, err)
	}
	conn.Close()
	span := s.span()
	if span["name"] != "realtime" || span["gen_ai.operation.name"] != "realtime" || span["http.response.status_code"] != "101" {
		t.Errorf("Span: %v", span)
	}
	if got := s.points("gen_ai.server.request.duration"); got["gen_ai.operation.name=realtime"] != "1" {
		t.Errorf("Duration of the session: %v", got)
	}
	// the messages of the session are counted: one from the client, two
	// from the server, and a client that left without the closing handshake
	if span["dh.websocket.messages.received"] != "1" || span["dh.websocket.messages.sent"] != "2" ||
		span["dh.websocket.bytes.received"] != "26" || span["dh.websocket.closed"] != "false" {
		t.Errorf("Messages of the session: %v", span)
	}
}

func TestAnErrorOfTheServerIsTheServers(t *testing.T) {
	s := serve(t, nil)
	request := chat("no-such-model", false, false, "hi")
	_, _, direct := post(t, s.Direct+"/v1/chat/completions", request)
	status, headers, relayed := post(t, s.URL+"/v1/chat/completions", request)
	if status != 404 || relayed != direct || headers.Get(core.GatewayErrorHeader) != "" {
		t.Errorf("Got %d %q %q", status, headers.Get(core.GatewayErrorHeader), relayed)
	}
	span := s.span()
	if span["http.response.status_code"] != "404" || span["dh.gateway.error"] != "" || span["gen_ai.request.model"] != "no-such-model" || span["gen_ai.response.model"] != "" {
		t.Errorf("Span: %v", span)
	}
	// the model a client asks for is not a label of the metrics
	duration := s.points("gen_ai.server.request.duration")
	if duration["error.type=404,gen_ai.operation.name=chat"] != "1" || len(duration) != 1 {
		t.Errorf("Duration: %v", duration)
	}

	// a server that dies in the middle of a stream
	stream := chat("mock-model", true, true, "hi")
	body, _ := json.Marshal(stream)
	failing, _ := http.NewRequest(http.MethodPost, s.URL+"/v1/chat/completions", bytes.NewReader(body))
	failing.Header.Set("Content-Type", "application/json")
	failing.Header.Set("X-Mock-Abort-After", "2")
	response, err := http.DefaultClient.Do(failing)
	if err != nil {
		t.Fatal(err)
	}
	partial, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err == nil || !strings.Contains(string(partial), `"content":" t1"`) {
		t.Errorf("The client got %q and no error", partial)
	}
	span = s.span()
	if span["dh.gateway.error"] != "upstream" || span["status"] != "Error" {
		t.Errorf("Span of the cut stream: %v", span)
	}
}

func TestAnErrorOfTheGatewayLooksLikeOneOfTheAPI(t *testing.T) {
	listener, _ := net.Listen("tcp", "127.0.0.1:0")
	gone := "http://" + listener.Addr().String()
	listener.Close()
	s := serveAt(t, gone, nil, func(options *Options, _ *pipeline.Options) { options.MaxBodySize = 1000 })
	type failure struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	status, headers, body := post(t, s.URL+"/v1/chat/completions", chat("mock-model", false, false, "hi"))
	var got failure
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("The body is %q", body)
	}
	if status != 502 || headers.Get(core.GatewayErrorHeader) != "upstream" || headers.Get("Content-Type") != "application/json" ||
		got.Error.Type != "server_error" || got.Error.Code != "gateway_upstream" || !strings.Contains(got.Error.Message, "could not reach the model server") {
		t.Errorf("Got %d %v %s", status, headers, body)
	}
	if duration := s.points("gen_ai.server.request.duration"); duration["error.type=upstream,gen_ai.operation.name=chat"] != "1" {
		t.Errorf("Duration: %v", duration)
	}

	status, headers, body = post(t, s.URL+"/v1/chat/completions", chat("mock-model", false, false, strings.Repeat("long ", 400)))
	json.Unmarshal([]byte(body), &got) // nolint: errcheck
	if status != 413 || headers.Get(core.GatewayErrorHeader) != "too_large" || got.Error.Type != "invalid_request_error" || got.Error.Code != "gateway_too_large" {
		t.Errorf("Got %d %s", status, body)
	}
}

func TestACompressedAnswerIsRelayedAndNotRead(t *testing.T) {
	s := serve(t, nil)
	request := chat("mock-model", false, false, "hi")
	_, directHeaders, direct := post(t, s.Direct+"/v1/chat/completions", request, "X-Mock-Gzip", "1", "Accept-Encoding", "gzip")
	status, headers, relayed := post(t, s.URL+"/v1/chat/completions", request, "X-Mock-Gzip", "1", "Accept-Encoding", "gzip")
	if status != 200 || relayed != direct || headers.Get("Content-Encoding") != "gzip" || directHeaders.Get("Content-Encoding") != "gzip" {
		t.Fatalf("Through the gateway %d %q (%s), directly %q", status, relayed, headers.Get("Content-Encoding"), direct)
	}
	span := s.span()
	if span["gen_ai.request.model"] != "mock-model" || span["gen_ai.response.model"] != "" || span["gen_ai.usage.output_tokens"] != "" {
		t.Errorf("Span: %v", span)
	}
	if got := s.points("dh.gateway.observe.skipped"); got["body=response,gen_ai.operation.name=chat,reason=compressed"] != "1" {
		t.Errorf("Skipped: %v", got)
	}
}

func TestACompressedRequestIsRelayedAndCountedAsNotRead(t *testing.T) {
	s := serve(t, nil)
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	json.NewEncoder(writer).Encode(chat("mock-model", false, false, "hi")) // nolint: errcheck
	writer.Close()
	// the mock does not decompress: what matters is what the gateway does with it
	status, _, _ := post(t, s.URL+"/v1/chat/completions", compressed.Bytes(), "Content-Encoding", "gzip")
	span := s.span()
	if status != 400 || span["gen_ai.request.model"] != "" {
		t.Errorf("Got %d, span %v", status, span)
	}
	if stats := s.mock.Stats(); stats.LastBodyBytes != int64(compressed.Len()) {
		t.Errorf("The server received %d bytes of the %d sent", stats.LastBodyBytes, compressed.Len())
	}
	if got := s.points("dh.gateway.observe.skipped"); got["body=request,gen_ai.operation.name=chat,reason=compressed"] != "1" {
		t.Errorf("Skipped: %v", got)
	}
}

func TestBodiesAreNotReadWhenToldNotTo(t *testing.T) {
	s := serve(t, func(options *Options, _ *pipeline.Options) { options.Observe = ObserveRoute })
	status, _, body := post(t, s.URL+"/v1/chat/completions", chat("mock-model", false, false, "hi"))
	span := s.span()
	if status != 200 || !strings.Contains(body, "t0 t1") || span["name"] != "chat" || span["gen_ai.operation.name"] != "chat" {
		t.Errorf("Got %d, span %v", status, span)
	}
	for name := range span {
		if strings.HasPrefix(name, "gen_ai.") && name != "gen_ai.operation.name" {
			t.Errorf("With observe: route the span has %s", name)
		}
	}
	if got := s.points("gen_ai.server.request.duration"); got["gen_ai.operation.name=chat"] != "1" {
		t.Errorf("Duration: %v", got)
	}
	if _, err := New(Options{Observe: "everything"}); err == nil {
		t.Error("An unknown value of observe was accepted")
	}
}

func TestALargePromptIsRelayedWhole(t *testing.T) {
	s := serve(t, nil)
	image := "data:image/png;base64," + base64.StdEncoding.EncodeToString(make([]byte, 5<<20))
	request := chat("mock-model", false, false, []any{
		map[string]any{"type": "text", "text": "what is this"},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": image}},
	})
	status, _, body := post(t, s.URL+"/v1/chat/completions", request)
	span := s.span()
	// three words and an image: the server read the whole prompt
	if status != 200 || !strings.Contains(body, `"prompt_tokens":4`) || span["gen_ai.request.model"] != "mock-model" || span["gen_ai.usage.input_tokens"] != "4" {
		t.Errorf("Got %d %.200s, span %v", status, body, span)
	}
}

func TestAPromptWithMoreThanTextArrivesUnchanged(t *testing.T) {
	s := serve(t, nil)
	audio := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0, 1, 0xfe, 0xff}, 50000))
	// the model after everything else, as the client libraries write it
	request := `{"messages":[{"role":"user","content":[` +
		`{"type":"text","text":"look and listen \"closely\" {not a brace}"},` +
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,` + base64.StdEncoding.EncodeToString(make([]byte, 300000)) + `","detail":"high"}},` +
		`{"type":"image_url","image_url":{"url":"https://images.example/cat.png?a=1&b=%2F"}},` +
		`{"type":"input_audio","input_audio":{"data":"` + audio + `","format":"wav"}},` +
		`{"type":"file","file":{"filename":"report \\ final.pdf","file_data":"data:application/pdf;base64,JVBERi0="}}` +
		`]}],"stream":false,"max_completion_tokens":3,"model":"mock-model"}`
	sent := sha256.Sum256([]byte(request))
	for _, target := range []string{s.Direct, s.URL} {
		status, _, body := post(t, target+"/v1/chat/completions", request)
		// seven words, and one token for each of the four parts that are not text
		if status != 200 || !strings.Contains(body, `"prompt_tokens":11`) {
			t.Fatalf("%s: %d %.200s", target, status, body)
		}
		if stats := s.mock.Stats(); stats.LastBodySHA256 != hex.EncodeToString(sent[:]) || stats.LastBodyBytes != int64(len(request)) {
			t.Errorf("%s: the server received %d bytes with another content than the %d sent", target, stats.LastBodyBytes, len(request))
		}
	}
	span := s.span()
	if span["gen_ai.request.model"] != "mock-model" || span["gen_ai.request.stream"] != "false" || span["gen_ai.request.max_tokens"] != "3" ||
		span["gen_ai.usage.input_tokens"] != "11" {
		t.Errorf("Span: %v", span)
	}
	// nothing of the prompt is in the span
	for name, value := range span {
		if len(value) > 200 || strings.Contains(value, "closely") || strings.Contains(value, "images.example") {
			t.Errorf("The span says too much in %s: %.80s", name, value)
		}
	}
}

func TestTheProviderIsNamedWhenTheConfigurationNamesIt(t *testing.T) {
	s := serve(t, func(options *Options, _ *pipeline.Options) { options.Provider = "vllm" })
	if status, _, body := post(t, s.URL+"/v1/chat/completions", chat("mock-model", false, false, "hi")); status != 200 {
		t.Fatalf("Got %d %s", status, body)
	}
	if span := s.span(); span["gen_ai.provider.name"] != "vllm" || span["gen_ai.operation.name"] != "chat" {
		t.Errorf("Span: %v", span)
	}
	if got := s.points("gen_ai.server.request.duration"); got["gen_ai.operation.name=chat,gen_ai.provider.name=vllm,gen_ai.response.model=mock-model"] != "1" {
		t.Errorf("Duration: %v", got)
	}
	tokens := s.points("gen_ai.client.token.usage")
	if tokens["gen_ai.operation.name=chat,gen_ai.provider.name=vllm,gen_ai.response.model=mock-model,gen_ai.token.type=output"] != "1/5" {
		t.Errorf("Token usage: %v", tokens)
	}
	// what is plain HTTP for the gateway has no attribute of generative AI
	post(t, s.URL+"/v1/some/new/endpoint", `{}`)
	if span := s.span(); span["gen_ai.provider.name"] != "" {
		t.Errorf("Span of an unknown endpoint: %v", span)
	}
}

func TestPromptsAndAnswersAreCapturedOnlyWhenAsked(t *testing.T) {
	// by default nothing of either is in the span: see TestAChatIsRelayedAndRead
	s := serve(t, func(_ *Options, options *pipeline.Options) {
		options.ContentCapture, options.ContentMaxBytes = true, 200
	})
	status, _, body := post(t, s.URL+"/v1/chat/completions", chat("mock-model", false, false, "three words here"))
	span := s.span()
	if status != 200 || !strings.Contains(span["dh.request.body"], `"content":"three words here"`) || !strings.HasPrefix(span["dh.response.body"], body[:150]) {
		t.Errorf("Span: %v", span)
	}
	// what the gateway reads for its telemetry is read as before
	if span["gen_ai.request.model"] != "mock-model" || span["gen_ai.usage.output_tokens"] != "5" {
		t.Errorf("Span: %v", span)
	}
	// the key of the client is in a header, and headers are not captured
	for name, value := range span {
		if strings.Contains(value, "sk-secret-key") {
			t.Errorf("The span has the key of the client in %s", name)
		}
	}

	// a stream: its first events
	post(t, s.URL+"/v1/chat/completions", chat("mock-model", true, true, "hi"))
	if span := s.span(); !strings.HasPrefix(span["dh.response.body"], `data: {"choices":[{"delta":{"content":"","role":"assistant"}`) ||
		span["dh.response.body.truncated"] != "true" || span["gen_ai.usage.output_tokens"] != "5" {
		t.Errorf("Span of a stream: %v", span)
	}

	// an image in a prompt is cut with the rest; an audio upload is counted
	image := "data:image/png;base64," + base64.StdEncoding.EncodeToString(make([]byte, 1<<20))
	post(t, s.URL+"/v1/chat/completions", chat("mock-model", false, false, []any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": image}}}))
	if span := s.span(); len(span["dh.request.body"]) != 200 || span["dh.request.body.truncated"] != "true" || span["gen_ai.request.model"] != "mock-model" {
		t.Errorf("Span of a prompt with an image: %d bytes kept, %v", len(span["dh.request.body"]), span["dh.request.body.truncated"])
	}
	contentType, upload := form(t, [3]string{"file", "speech.wav", strings.Repeat("a", 5000)}, [3]string{"model", "", "mock-model"})
	request, _ := http.NewRequest(http.MethodPost, s.URL+"/v1/audio/transcriptions", bytes.NewReader(upload))
	request.Header.Set("Content-Type", contentType)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, response.Body) // nolint: errcheck
	response.Body.Close()
	if span := s.span(); span["dh.request.body.omitted"] != "binary" || span["dh.request.body"] != "" || span["gen_ai.request.model"] != "mock-model" ||
		span["dh.response.body"] != `{"text":"5000 bytes of audio"}` {
		t.Errorf("Span of an upload: %v", span)
	}
}

func TestAClientThatLeavesStopsTheGeneration(t *testing.T) {
	s := serve(t, nil)
	body, _ := json.Marshal(chat("mock-model", true, false, "hi"))
	ctx, cancel := context.WithCancel(context.Background())
	request, _ := http.NewRequestWithContext(ctx, http.MethodPost, s.URL+"/v1/chat/completions", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Mock-Tokens", "1000")
	request.Header.Set("X-Mock-Interval", "10ms")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	buffer := make([]byte, 64)
	response.Body.Read(buffer) // nolint: errcheck
	cancel()
	response.Body.Close()
	deadline := time.Now().Add(2 * time.Second)
	for s.mock.Stats().Cancelled == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if s.mock.Stats().Cancelled != 1 {
		t.Fatal("The server goes on generating for a client that left")
	}
	span := s.span()
	if span["dh.gateway.error"] != "" {
		t.Errorf("Span: %v", span)
	}
	if got := s.points("gen_ai.server.request.duration"); got["error.type=client_closed,gen_ai.operation.name=chat,gen_ai.response.model=mock-model"] != "1" {
		t.Errorf("Duration: %v", got)
	}
}

// brokenTransport is a defect of the gateway on the way to the server.
type brokenTransport struct{}

func (brokenTransport) RoundTrip(*http.Request) (*http.Response, error) {
	panic("a bug in the gateway")
}

func TestADefectOfTheGatewayIsNotAClientThatLeft(t *testing.T) {
	s := serve(t, func(options *Options, _ *pipeline.Options) {
		workload := options.Upstream.(upstream)
		workload.transport = brokenTransport{}
		options.Upstream = workload
	})
	status, headers, _ := post(t, s.URL+"/v1/chat/completions", chat("mock-model", false, false, "hi"))
	if status != http.StatusInternalServerError || headers.Get(core.GatewayErrorHeader) != "" {
		t.Errorf("The client got %d %q", status, headers.Get(core.GatewayErrorHeader))
	}
	s.span()
	if got := s.points("gen_ai.server.request.duration"); got["error.type=internal,gen_ai.operation.name=chat"] != "1" {
		t.Errorf("Duration: %v", got)
	}
}

func TestOperationsAreRecognisedByTheEndOfThePath(t *testing.T) {
	cases := map[string]string{
		"POST /v1/chat/completions":         "chat",
		"POST /openai/v1/chat/completions/": "chat",
		"POST /chat/completions":            "chat",
		"POST /v1/completions":              "text_completion",
		"POST /v1/responses":                "responses",
		"GET /v1/responses/resp_1":          "",
		"GET /v1/chat/completions":          "",
		"POST /v1/embeddings":               "embeddings",
		"POST /v1/audio/speech":             "audio/speech",
		"POST /v1/audio/translations":       "audio/translations",
		"POST /v1/images/edits":             "images/edits",
		"POST /v1/moderations":              "moderations",
		"POST /rerank":                      "rerank",
		"POST /v1/score":                    "score",
		"POST /pooling":                     "pooling",
		"POST /classify":                    "classify",
		"GET /v1/realtime":                  "realtime",
		"GET /v1/models":                    "",
		"POST /api/chat":                    "",
		"POST /tokenize":                    "",
		"POST /v1/files":                    "",
		"POST /embed":                       "",
	}
	for request, want := range cases {
		method, path, _ := strings.Cut(request, " ")
		got := ""
		if known := recognise(method, path); known != nil {
			got = known.name
		}
		if got != want {
			t.Errorf("%s is %q, want %q", request, got, want)
		}
	}
}
