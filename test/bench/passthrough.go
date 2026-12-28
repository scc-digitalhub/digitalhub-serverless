// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/gorilla/websocket"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/scc-digitalhub/digitalhub-serverless/test/harness"
)

// The pass-through scenarios measure what a client sees of a server that
// already speaks the protocol. The server is a mock inside this command, with
// a fixed, known timing. With -target=direct the client talks to it straight,
// which is the reference; with -target=gateway the gateway is in between, and
// the difference is its overhead. With -target=proxy a plain reverse proxy is
// in between, which tells what part of it any proxy has.

// Timing of the mock streams.
const (
	httpStreamFirst    = 20 * time.Millisecond
	httpStreamInterval = 10 * time.Millisecond
	httpStreamChunks   = 50

	openAIFirstToken    = 50 * time.Millisecond
	openAITokenInterval = 20 * time.Millisecond // 50 tokens per second
	openAITokens        = 100
)

// mockUpstream is the workload of the HTTP pass-through scenarios.
func mockUpstream() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /echo", func(w http.ResponseWriter, request *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		// The answer begins while the request is still read. Without this an
		// HTTP/1.1 server drops what is left of the request at the first
		// write, and the echo is whole only when the body came in one piece.
		http.NewResponseController(w).EnableFullDuplex() // nolint: errcheck
		io.Copy(w, request.Body)                         // nolint: errcheck
	})
	mux.HandleFunc("GET /stream", func(w http.ResponseWriter, request *http.Request) {
		serveEvents(w, request, httpStreamFirst, httpStreamInterval, httpStreamChunks, func(index int) string {
			return "data: chunk " + strconv.Itoa(index) + "\n\n"
		}, "")
	})
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"object":"list","data":[{"id":"bench","object":"model"}]}`) // nolint: errcheck
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, request *http.Request) {
		var chat struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		if err := json.NewDecoder(request.Body).Decode(&chat); err != nil {
			http.Error(w, `{"error":{"message":"invalid JSON","type":"invalid_request_error"}}`, http.StatusBadRequest)
			return
		}
		if !chat.Stream {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"id":"chatcmpl-bench","object":"chat.completion","model":"bench",`+ // nolint: errcheck
				`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],`+
				`"usage":{"prompt_tokens":1000,"completion_tokens":1,"total_tokens":1001}}`)
			return
		}
		serveEvents(w, request, openAIFirstToken, openAITokenInterval, openAITokens, func(int) string {
			return `data: {"id":"chatcmpl-bench","object":"chat.completion.chunk","model":"bench","choices":[{"index":0,"delta":{"content":"tok "}}]}` + "\n\n"
		}, `data: {"id":"chatcmpl-bench","object":"chat.completion.chunk","model":"bench","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":100,"total_tokens":110}}`+
			"\n\ndata: [DONE]\n\n")
	})
	return mux
}

// heldHeader says, in nanoseconds, how long serveEvents held the first event.
// Its timer fires up to a millisecond late, by an amount that changes from
// run to run: more than what is to be measured. The client takes out the time
// that was really spent, not the time that was asked for.
const heldHeader = "X-Bench-Held"

// serveEvents writes `count` server-sent events on an absolute schedule: the
// first one after `first`, then one every `interval`, so delays do not add up.
func serveEvents(w http.ResponseWriter, request *http.Request, first, interval time.Duration, count int, event func(index int) string, trailer string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	start := time.Now()
	for index := range count {
		due := start.Add(first + time.Duration(index)*interval)
		select {
		case <-request.Context().Done():
			return
		case <-time.After(time.Until(due)):
		}
		if index == 0 {
			w.Header().Set(heldHeader, strconv.FormatInt(int64(time.Since(start)), 10))
		}
		if _, err := io.WriteString(w, event(index)); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
	io.WriteString(w, trailer) // nolint: errcheck
}

// front starts the mock server and puts the target in front of it. name is
// the scenario, for the directory of the configuration and the log;
// attributes are added to the interface.
func (r *runner) front(name, iface string, attributes map[string]any) (*harness.Front, func(), error) {
	server, url, err := localServer(mockUpstream())
	if err != nil {
		return nil, nil, err
	}
	front, err := r.passthrough(name, harness.Passthrough{Interface: iface, UpstreamHTTP: url, Attributes: attributes})
	if err != nil {
		server.Close()
		return nil, nil, err
	}
	return front, func() { front.Stop(); server.Close() }, nil
}

// passthrough puts the target in front of a workload that is already
// running.
func (r *runner) passthrough(name string, workload harness.Passthrough) (*harness.Front, error) {
	workDir := filepath.Join(r.workRoot, name)
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return nil, err
	}
	return harness.StartPassthrough(harness.Options{Target: r.target, Binary: r.binary, WorkDir: workDir, LogLevel: r.logLevel}, workload)
}

func (r *runner) passthroughEcho(name string, size int) ScenarioResult {
	result := ScenarioResult{
		Name:        name,
		Description: fmt.Sprintf("http pass-through: POST %d bytes to a server that returns them", size),
		Concurrency: 8, BodyBytes: size,
	}
	front, stop, err := r.front(result.Name, "http", nil)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	defer stop()
	client := newClient(result.Concurrency)
	body := bytes.Repeat([]byte{'a'}, size)
	pgid, hasGroup := front.ProcessGroup()
	r.closedLoop(&result, result.Concurrency, pgid, hasGroup, func() bool {
		return sendOne(client, http.MethodPost, front.HTTP+"/echo", "application/octet-stream", body)
	})
	return result
}

func (r *runner) passthroughHTTPStream() ScenarioResult {
	result := ScenarioResult{
		Name: "pt-http-stream",
		Description: fmt.Sprintf("http pass-through: a stream of %d server-sent events, the first after %s, then one every %s",
			httpStreamChunks, httpStreamFirst, httpStreamInterval),
		Concurrency: 8,
	}
	front, stop, err := r.front(result.Name, "http", nil)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	defer stop()
	client := newClient(result.Concurrency)
	r.streamLoad(&result, front, httpStreamInterval, func() (*http.Response, error) {
		return client.Get(front.HTTP + "/stream")
	})
	return result
}

func (r *runner) openAIStream(streams int) ScenarioResult {
	result := ScenarioResult{
		Name: fmt.Sprintf("openai-chat-stream-%d", streams),
		Description: fmt.Sprintf("openai pass-through: %d concurrent streamed chat completions of %d tokens, the first after %s, then one every %s",
			streams, openAITokens, openAIFirstToken, openAITokenInterval),
		Concurrency: streams,
	}
	front, stop, err := r.front(result.Name, "openai", nil)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	defer stop()
	client := newClient(streams)
	body := []byte(`{"model":"bench","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"Tell me a story."}]}`)
	r.streamLoad(&result, front, openAITokenInterval, func() (*http.Response, error) {
		return client.Post(front.HTTP+"/v1/chat/completions", "application/json", bytes.NewReader(body))
	})
	return result
}

// openAIImage measures a large prompt. observe says whether the gateway reads
// the bodies: with false the interface has observe: route, and the difference
// between the two is what reading costs.
func (r *runner) openAIImage(observe bool) ScenarioResult {
	const imageBytes = 5 * 1024 * 1024
	result := ScenarioResult{
		Name:        "openai-chat-image-5m",
		Description: "openai pass-through: chat completion whose prompt carries a 5 MB inline image, not streamed",
		Concurrency: 4,
	}
	var attributes map[string]any
	if !observe {
		result.Name += "-route"
		result.Description += "; the gateway does not read the bodies (observe: route)"
		attributes = map[string]any{"observe": "route"}
	}
	front, stop, err := r.front(result.Name, "openai", attributes)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	defer stop()
	body := []byte(`{"model":"bench","messages":[{"role":"user","content":[{"type":"text","text":"Describe the image."},` +
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,` + strings.Repeat("QUJD", imageBytes/4) + `"}}]}]}`)
	result.BodyBytes = len(body)
	client := newClient(result.Concurrency)
	pgid, hasGroup := front.ProcessGroup()
	r.closedLoop(&result, result.Concurrency, pgid, hasGroup, func() bool {
		return sendOne(client, http.MethodPost, front.HTTP+"/v1/chat/completions", "application/json", body)
	})
	return result
}

// streamLoad runs a closed loop of streamed requests and adds to the load
// measures the time to the first event and the time between events.
func (r *runner) streamLoad(result *ScenarioResult, front *harness.Front, interval time.Duration, open func() (*http.Response, error)) {
	type sample struct {
		end     time.Time
		ttfb    time.Duration
		transit time.Duration
		gaps    []time.Duration
	}
	var (
		mu      sync.Mutex
		samples []sample
	)
	pgid, hasGroup := front.ProcessGroup()
	measureFrom, stopAt := r.closedLoop(result, result.Concurrency, pgid, hasGroup, func() bool {
		begin := time.Now()
		response, err := open()
		if err != nil {
			return false
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			return false
		}
		ttfb, gaps, err := readEvents(response.Body, begin)
		if err != nil || len(gaps) == 0 {
			return false
		}
		held, err := strconv.ParseInt(response.Header.Get(heldHeader), 10, 64)
		if err != nil {
			return false
		}
		mu.Lock()
		samples = append(samples, sample{end: time.Now(), ttfb: ttfb, transit: ttfb - time.Duration(held), gaps: gaps})
		mu.Unlock()
		return true
	})

	var ttfbs, transits, gaps []time.Duration
	for _, s := range samples {
		if s.end.Before(measureFrom) || s.end.After(stopAt) {
			continue
		}
		ttfbs = append(ttfbs, s.ttfb)
		transits = append(transits, s.transit)
		gaps = append(gaps, s.gaps...)
	}
	if len(ttfbs) == 0 {
		return
	}
	sort.Slice(ttfbs, func(i, j int) bool { return ttfbs[i] < ttfbs[j] })
	sort.Slice(transits, func(i, j int) bool { return transits[i] < transits[j] })
	sort.Slice(gaps, func(i, j int) bool { return gaps[i] < gaps[j] })
	result.TTFBP50Ms = percentileMs(ttfbs, 0.50)
	result.TTFBP99Ms = percentileMs(ttfbs, 0.99)
	result.FirstEventTransitP50Ms = percentileMs(transits, 0.50)
	result.FirstEventTransitP99Ms = percentileMs(transits, 0.99)
	result.ChunkIntervalMs = float64(interval) / float64(time.Millisecond)
	result.ChunkGapP50Ms = percentileMs(gaps, 0.50)
	result.ChunkGapP99Ms = percentileMs(gaps, 0.99)
}

// readEvents reads server-sent events to the end of the stream and returns
// the time from begin to the first one and the times between the others.
// The final "[DONE]" marker of OpenAI streams is not an event.
func readEvents(body io.Reader, begin time.Time) (ttfb time.Duration, gaps []time.Duration, err error) {
	reader := bufio.NewReaderSize(body, 64*1024)
	var previous time.Time
	for {
		line, readErr := reader.ReadSlice('\n')
		if bytes.HasPrefix(line, []byte("data:")) && !bytes.Contains(line, []byte("[DONE]")) {
			now := time.Now()
			if previous.IsZero() {
				ttfb = now.Sub(begin)
			} else {
				gaps = append(gaps, now.Sub(previous))
			}
			previous = now
		}
		if readErr == io.EOF {
			return ttfb, gaps, nil
		}
		if readErr != nil && readErr != bufio.ErrBufferFull {
			return ttfb, gaps, readErr
		}
	}
}

// mockExtProc is an Envoy external processor that lets everything continue.
type mockExtProc struct {
	extprocv3.UnimplementedExternalProcessorServer
}

func (mockExtProc) Process(stream extprocv3.ExternalProcessor_ProcessServer) error {
	for {
		request, err := stream.Recv()
		if err != nil {
			return nil // the client closed the stream
		}
		response := &extprocv3.ProcessingResponse{}
		switch request.Request.(type) {
		case *extprocv3.ProcessingRequest_RequestHeaders:
			response.Response = &extprocv3.ProcessingResponse_RequestHeaders{RequestHeaders: &extprocv3.HeadersResponse{}}
		case *extprocv3.ProcessingRequest_RequestBody:
			response.Response = &extprocv3.ProcessingResponse_RequestBody{RequestBody: &extprocv3.BodyResponse{}}
		case *extprocv3.ProcessingRequest_ResponseHeaders:
			response.Response = &extprocv3.ProcessingResponse_ResponseHeaders{ResponseHeaders: &extprocv3.HeadersResponse{}}
		case *extprocv3.ProcessingRequest_ResponseBody:
			response.Response = &extprocv3.ProcessingResponse_ResponseBody{ResponseBody: &extprocv3.BodyResponse{}}
		default:
			continue
		}
		if err := stream.Send(response); err != nil {
			return err
		}
	}
}

// webSocketEcho keeps connections open to a WebSocket server that sends each
// message back, and measures one message and its answer.
func (r *runner) webSocketEcho() ScenarioResult {
	result := ScenarioResult{
		Name:        "pt-websocket-echo",
		Description: "websocket pass-through: 8 connections that stay open to a server that returns each message; one 1 KB message and its answer",
		Concurrency: 8, BodyBytes: 1024,
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		result.Error = err.Error()
		return result
	}
	upgrader := websocket.Upgrader{}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		conn, err := upgrader.Upgrade(w, request, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			kind, message, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if conn.WriteMessage(kind, message) != nil {
				return
			}
		}
	})}
	go server.Serve(listener) // nolint: errcheck
	defer server.Close()

	front, err := r.passthrough(result.Name, harness.Passthrough{Interface: "websocket", UpstreamHTTP: "http://" + listener.Addr().String()})
	if err != nil {
		result.Error = err.Error()
		return result
	}
	defer front.Stop()
	// each connection is used by one exchange at a time
	connections := make(chan *websocket.Conn, result.Concurrency)
	for range result.Concurrency {
		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(front.HTTP, "http")+"/ws", nil)
		if err != nil {
			result.Error = err.Error()
			return result
		}
		defer conn.Close()
		connections <- conn
	}
	message := bytes.Repeat([]byte{'a'}, 1024)
	pgid, hasGroup := front.ProcessGroup()
	r.closedLoop(&result, result.Concurrency, pgid, hasGroup, func() bool {
		conn := <-connections
		defer func() { connections <- conn }()
		if conn.WriteMessage(websocket.TextMessage, message) != nil {
			return false
		}
		_, answer, err := conn.ReadMessage()
		return err == nil && len(answer) == len(message)
	})
	return result
}

// extProc plays Envoy: for each HTTP exchange it opens a processing stream and
// sends the four phases, waiting for the answer to each.
func (r *runner) extProc() ScenarioResult {
	result := ScenarioResult{
		Name:        "extproc-phases",
		Description: "extproc pass-through: one processing stream per exchange with four phases (request headers, 1 KB request body, response headers, 1 KB response body), each answered before the next",
		Concurrency: 8, BodyBytes: 1024,
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		result.Error = err.Error()
		return result
	}
	server := grpc.NewServer()
	extprocv3.RegisterExternalProcessorServer(server, mockExtProc{})
	go server.Serve(listener) // nolint: errcheck
	defer server.Stop()

	front, err := r.passthrough(result.Name, harness.Passthrough{Interface: "extproc", UpstreamGRPC: listener.Addr().String()})
	if err != nil {
		result.Error = err.Error()
		return result
	}
	defer front.Stop()
	conn, err := grpc.NewClient(front.GRPC, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		result.Error = err.Error()
		return result
	}
	defer conn.Close()
	client := extprocv3.NewExternalProcessorClient(conn)

	headers := &extprocv3.HttpHeaders{Headers: &corev3.HeaderMap{Headers: []*corev3.HeaderValue{
		{Key: ":method", RawValue: []byte("POST")},
		{Key: ":path", RawValue: []byte("/v1/chat/completions")},
		{Key: "content-type", RawValue: []byte("application/json")},
	}}}
	body := &extprocv3.HttpBody{Body: bytes.Repeat([]byte{'a'}, 1024), EndOfStream: true}
	phases := []*extprocv3.ProcessingRequest{
		{Request: &extprocv3.ProcessingRequest_RequestHeaders{RequestHeaders: headers}},
		{Request: &extprocv3.ProcessingRequest_RequestBody{RequestBody: body}},
		{Request: &extprocv3.ProcessingRequest_ResponseHeaders{ResponseHeaders: headers}},
		{Request: &extprocv3.ProcessingRequest_ResponseBody{ResponseBody: body}},
	}
	pgid, hasGroup := front.ProcessGroup()
	r.closedLoop(&result, result.Concurrency, pgid, hasGroup, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		stream, err := client.Process(ctx)
		if err != nil {
			return false
		}
		for _, phase := range phases {
			if err := stream.Send(phase); err != nil {
				return false
			}
			if _, err := stream.Recv(); err != nil {
				return false
			}
		}
		return stream.CloseSend() == nil
	})
	return result
}
