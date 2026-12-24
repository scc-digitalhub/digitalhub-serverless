// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package openaitest has a scripted stand-in for a server of the OpenAI
// APIs: the tests, the conformance suite and the benchmarks of the openai
// interface run against it, directly and through the gateway. What it
// answers depends only on the request, so two runs can be compared.
//
// It takes what a client may send in a prompt besides text: a part of a
// message that is an image, an audio or a file counts as one input token,
// so that the usage of an answer says how many parts arrived.
//
// A request steers the mock with headers:
//
//	X-Mock-Tokens      how many tokens the answer has (default: max_tokens, else 8)
//	X-Mock-Interval    time between two tokens of a stream, as "20ms" (default: none)
//	X-Mock-Fail        the status to answer with, in place of an answer
//	X-Mock-Abort-After close the connection after this many tokens of a stream
//	X-Mock-Gzip        compress the answer
package openaitest

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// Mock is the stand-in server.
type Mock struct {
	// Models are the models it lists and answers for; a request for another
	// one is answered with 404, as servers do.
	Models []string

	requests  atomic.Int64
	cancelled atomic.Int64

	mu          sync.Mutex
	lastHeaders http.Header
	lastBody    string // SHA-256 of the body of the last request, in hexadecimal
	lastBytes   int64
}

// Stats is what the mock saw, for a test to ask.
type Stats struct {
	Requests int64 `json:"requests"`
	// Cancelled counts the requests whose client went away before the end
	// of the answer.
	Cancelled   int64       `json:"cancelled"`
	LastHeaders http.Header `json:"last_headers"`
	// LastBodySHA256 and LastBodyBytes describe the body of the last request
	// as the mock received it, for a test to see that it arrived unchanged.
	LastBodySHA256 string `json:"last_body_sha256"`
	LastBodyBytes  int64  `json:"last_body_bytes"`
}

// New returns a mock that serves the given models; "mock-model" when none
// is given.
func New(models ...string) *Mock {
	if len(models) == 0 {
		models = []string{"mock-model"}
	}
	return &Mock{Models: models}
}

// Stats returns what the mock saw so far.
func (m *Mock) Stats() Stats {
	m.mu.Lock()
	defer m.mu.Unlock()
	return Stats{
		Requests: m.requests.Load(), Cancelled: m.cancelled.Load(), LastHeaders: m.lastHeaders.Clone(),
		LastBodySHA256: m.lastBody, LastBodyBytes: m.lastBytes,
	}
}

// hashed is a request body that is summed as it is read.
type hashed struct {
	io.ReadCloser
	sum   hash.Hash
	bytes int64
}

func (h *hashed) Read(p []byte) (int, error) {
	n, err := h.ReadCloser.Read(p)
	h.sum.Write(p[:n])
	h.bytes += int64(n)
	return n, err
}

// ServeHTTP implements http.Handler.
func (m *Mock) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSuffix(r.URL.Path, "/")
	if path == "/mock/stats" {
		writeJSON(w, r, http.StatusOK, m.Stats())
		return
	}
	if path == "/health" {
		w.WriteHeader(http.StatusOK)
		return
	}
	// The list of models is what a gateway asks again and again to know that
	// the server is ready. Like the health route, it is not a request of a
	// test: it is not counted, and it does not replace the last one recorded.
	if r.Method == http.MethodGet && strings.HasSuffix(path, "/models") {
		m.list(w, r)
		return
	}
	m.requests.Add(1)
	m.mu.Lock()
	m.lastHeaders = r.Header.Clone()
	m.mu.Unlock()
	body := &hashed{ReadCloser: r.Body, sum: sha256.New()}
	r.Body = body
	defer func() {
		m.mu.Lock()
		m.lastBody, m.lastBytes = hex.EncodeToString(body.sum.Sum(nil)), body.bytes
		m.mu.Unlock()
	}()
	if status, _ := strconv.Atoi(r.Header.Get("X-Mock-Fail")); status != 0 {
		io.Copy(io.Discard, r.Body) // nolint: errcheck
		writeError(w, r, status, "the mock was asked to fail", "mock_error")
		return
	}
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/chat/completions"):
		m.generate(w, r, "chat")
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/completions"):
		m.generate(w, r, "text")
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/responses"):
		m.generate(w, r, "responses")
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/embeddings"):
		m.embed(w, r)
	case r.Method == http.MethodPost && (strings.HasSuffix(path, "/audio/transcriptions") || strings.HasSuffix(path, "/audio/translations")):
		m.transcribe(w, r)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/audio/speech"):
		m.speak(w, r)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/images/generations"):
		m.draw(w, r)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/images/edits"):
		m.edit(w, r)
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/realtime"):
		m.realtime(w, r)
	default:
		// an endpoint the mock does not have: what it got, for a test to
		// see that it arrived whole
		body, _ := io.ReadAll(r.Body)
		writeJSON(w, r, http.StatusOK, map[string]any{
			"mock": "unknown endpoint", "method": r.Method, "path": r.URL.Path, "query": r.URL.RawQuery, "body_bytes": len(body),
		})
	}
}

// list answers with the models the mock serves.
func (m *Mock) list(w http.ResponseWriter, r *http.Request) {
	models := make([]map[string]any, len(m.Models))
	for index, model := range m.Models {
		models[index] = map[string]any{"id": model, "object": "model", "created": 1700000000, "owned_by": "mock"}
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"object": "list", "data": models})
}

func writeJSON(w http.ResponseWriter, r *http.Request, status int, value any) {
	body, _ := json.Marshal(value)
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("X-Mock-Gzip") != "" {
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(status)
		compressed := gzip.NewWriter(w)
		compressed.Write(body) // nolint: errcheck
		compressed.Close()
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	w.Write(body) // nolint: errcheck
}

func writeError(w http.ResponseWriter, r *http.Request, status int, message, code string) {
	kind := "invalid_request_error"
	if status >= 500 {
		kind = "server_error"
	}
	writeJSON(w, r, status, map[string]any{"error": map[string]any{"message": message, "type": kind, "param": nil, "code": code}})
}

// generation is what the mock reads of a request for text.
type generation struct {
	Model         string `json:"model"`
	Stream        bool   `json:"stream"`
	MaxTokens     int    `json:"max_tokens"`
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	Messages []struct {
		Content any `json:"content"`
	} `json:"messages"`
	Prompt any `json:"prompt"`
	Input  any `json:"input"`
}

// words counts the words of the texts of a value: the input tokens of the
// mock.
func words(value any) int {
	switch typed := value.(type) {
	case string:
		return len(strings.Fields(typed))
	case []any:
		total := 0
		for _, item := range typed {
			total += words(item)
		}
		return total
	case map[string]any:
		if text, isText := typed["text"].(string); isText {
			return len(strings.Fields(text))
		}
		if content, has := typed["content"]; has {
			return words(content)
		}
		return 1 // an image, an audio: one token each
	default:
		return 0
	}
}

func (m *Mock) serves(model string) bool {
	for _, served := range m.Models {
		if served == model {
			return true
		}
	}
	return false
}

// generate answers a chat, a completion or a response: tokens "t0 t1 ...",
// whole or as a stream.
func (m *Mock) generate(w http.ResponseWriter, r *http.Request, api string) {
	var request generation
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return // the client went away while sending
	}
	if err := json.Unmarshal(body, &request); err != nil {
		writeError(w, r, http.StatusBadRequest, "the body is not JSON: "+err.Error(), "invalid_json")
		return
	}
	if !m.serves(request.Model) {
		writeError(w, r, http.StatusNotFound, fmt.Sprintf("The model `%s` does not exist.", request.Model), "model_not_found")
		return
	}
	tokens := 8
	if request.MaxTokens > 0 {
		tokens = request.MaxTokens
	}
	if asked, err := strconv.Atoi(r.Header.Get("X-Mock-Tokens")); err == nil && asked >= 0 {
		tokens = asked
	}
	interval, _ := time.ParseDuration(r.Header.Get("X-Mock-Interval"))
	abortAfter, _ := strconv.Atoi(r.Header.Get("X-Mock-Abort-After"))
	input := words(request.Prompt) + words(request.Input)
	for _, message := range request.Messages {
		input += words(message.Content)
	}
	id := fmt.Sprintf("mock-%s-%d", api, len(body))
	token := func(index int) string {
		if index == 0 {
			return "t0"
		}
		return fmt.Sprintf(" t%d", index)
	}

	if !request.Stream {
		var text strings.Builder
		for index := range tokens {
			text.WriteString(token(index))
		}
		// a server that is busy for a while, for the tests of deadlines
		if interval > 0 {
			select {
			case <-time.After(interval * time.Duration(tokens)):
			case <-r.Context().Done():
				m.cancelled.Add(1)
				return
			}
		}
		switch api {
		case "chat":
			writeJSON(w, r, http.StatusOK, map[string]any{
				"id": id, "object": "chat.completion", "created": 1700000000, "model": request.Model,
				"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": text.String()}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": input, "completion_tokens": tokens, "total_tokens": input + tokens},
			})
		case "text":
			writeJSON(w, r, http.StatusOK, map[string]any{
				"id": id, "object": "text_completion", "created": 1700000000, "model": request.Model,
				"choices": []any{map[string]any{"index": 0, "text": text.String(), "finish_reason": "length"}},
				"usage":   map[string]any{"prompt_tokens": input, "completion_tokens": tokens, "total_tokens": input + tokens},
			})
		default:
			writeJSON(w, r, http.StatusOK, responseObject(id, request.Model, "completed", text.String(), input, tokens))
		}
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher := w.(http.Flusher)
	send := func(event string, value any) {
		data, _ := json.Marshal(value)
		if event != "" {
			fmt.Fprintf(w, "event: %s\n", event)
		}
		fmt.Fprintf(w, "data: %s\n\n", data)
		flusher.Flush()
	}
	chunk := func(delta map[string]any, finish any) map[string]any {
		choice := map[string]any{"index": 0, "finish_reason": finish}
		if api == "chat" {
			choice["delta"] = delta
		} else {
			choice["text"] = delta["content"]
		}
		object := "chat.completion.chunk"
		if api == "text" {
			object = "text_completion"
		}
		event := map[string]any{"id": id, "object": object, "created": 1700000000, "model": request.Model, "choices": []any{choice}}
		if request.StreamOptions.IncludeUsage {
			event["usage"] = nil
		}
		return event
	}
	var text strings.Builder
	if api == "responses" {
		send("response.created", map[string]any{"type": "response.created", "response": responseObject(id, request.Model, "in_progress", "", 0, 0)})
	} else if api == "chat" {
		send("", chunk(map[string]any{"role": "assistant", "content": ""}, nil))
	}
	for index := range tokens {
		if interval > 0 && index > 0 {
			select {
			case <-time.After(interval):
			case <-r.Context().Done():
				m.cancelled.Add(1)
				return
			}
		}
		if r.Context().Err() != nil {
			m.cancelled.Add(1)
			return
		}
		if abortAfter > 0 && index == abortAfter {
			panic(http.ErrAbortHandler) // the server dies in the middle of the answer
		}
		text.WriteString(token(index))
		if api == "responses" {
			send("response.output_text.delta", map[string]any{"type": "response.output_text.delta", "item_id": "msg_1", "output_index": 0, "content_index": 0, "delta": token(index)})
		} else {
			send("", chunk(map[string]any{"content": token(index)}, nil))
		}
	}
	switch {
	case api == "responses":
		send("response.completed", map[string]any{"type": "response.completed", "response": responseObject(id, request.Model, "completed", text.String(), input, tokens)})
		return // the responses API has no [DONE]
	case api == "chat":
		send("", chunk(map[string]any{}, "stop"))
	default:
		send("", chunk(map[string]any{"content": ""}, "length"))
	}
	if request.StreamOptions.IncludeUsage {
		object := "chat.completion.chunk"
		if api == "text" {
			object = "text_completion"
		}
		send("", map[string]any{
			"id": id, "object": object, "created": 1700000000, "model": request.Model, "choices": []any{},
			"usage": map[string]any{"prompt_tokens": input, "completion_tokens": tokens, "total_tokens": input + tokens},
		})
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
}

func responseObject(id, model, status, text string, input, output int) map[string]any {
	response := map[string]any{
		"id": id, "object": "response", "created_at": 1700000000, "model": model, "status": status,
		"output": []any{}, "parallel_tool_calls": true, "tool_choice": "auto", "tools": []any{}, "usage": nil,
	}
	if status == "completed" {
		response["output"] = []any{map[string]any{
			"id": "msg_1", "type": "message", "role": "assistant", "status": "completed",
			"content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}},
		}}
		response["usage"] = map[string]any{"input_tokens": input, "output_tokens": output, "total_tokens": input + output}
	}
	return response
}

func (m *Mock) embed(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Model string `json:"model"`
		Input any    `json:"input"`
	}
	body, _ := io.ReadAll(r.Body)
	if err := json.Unmarshal(body, &request); err != nil {
		writeError(w, r, http.StatusBadRequest, "the body is not JSON: "+err.Error(), "invalid_json")
		return
	}
	if !m.serves(request.Model) {
		writeError(w, r, http.StatusNotFound, fmt.Sprintf("The model `%s` does not exist.", request.Model), "model_not_found")
		return
	}
	inputs := 1
	if list, isList := request.Input.([]any); isList {
		inputs = len(list)
	}
	data := make([]any, inputs)
	for index := range data {
		vector := make([]float64, 8)
		for at := range vector {
			vector[at] = float64(index) + float64(at)/8
		}
		data[index] = map[string]any{"object": "embedding", "index": index, "embedding": vector}
	}
	tokens := words(request.Input)
	writeJSON(w, r, http.StatusOK, map[string]any{
		"object": "list", "model": request.Model, "data": data,
		"usage": map[string]any{"prompt_tokens": tokens, "total_tokens": tokens},
	})
}

// transcribe answers with the size of the audio it was sent, so that a test
// sees the upload arrived whole.
func (m *Mock) transcribe(w http.ResponseWriter, r *http.Request) {
	reader, err := r.MultipartReader()
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "the body is not a form: "+err.Error(), "invalid_form")
		return
	}
	model, size := "", int64(0)
	for {
		part, err := reader.NextPart()
		if err != nil {
			break
		}
		switch part.FormName() {
		case "model":
			value, _ := io.ReadAll(io.LimitReader(part, 1024))
			model = string(value)
		case "file":
			size, _ = io.Copy(io.Discard, part)
		}
	}
	if !m.serves(model) {
		writeError(w, r, http.StatusNotFound, fmt.Sprintf("The model `%s` does not exist.", model), "model_not_found")
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"text": fmt.Sprintf("%d bytes of audio", size)})
}

// speak answers with "audio": a header and then a second of silence in ten
// pieces, as a server that generates while it sends.
func (m *Mock) speak(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Model string `json:"model"`
	}
	body, _ := io.ReadAll(r.Body)
	json.Unmarshal(body, &request) // nolint: errcheck
	if !m.serves(request.Model) {
		writeError(w, r, http.StatusNotFound, fmt.Sprintf("The model `%s` does not exist.", request.Model), "model_not_found")
		return
	}
	interval, _ := time.ParseDuration(r.Header.Get("X-Mock-Interval"))
	w.Header().Set("Content-Type", "audio/wav")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("RIFF....WAVEfmt ")) // nolint: errcheck
	w.(http.Flusher).Flush()
	for range 10 {
		if interval > 0 {
			time.Sleep(interval)
		}
		w.Write(make([]byte, 1600)) // nolint: errcheck
		w.(http.Flusher).Flush()
	}
}

// picture is a stand-in for a generated image: bytes that say what it was
// made from, in base64 as the API gives an image.
func picture(index int, description string) map[string]any {
	return map[string]any{"b64_json": base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "\x89PNG image %d: %s", index, description))}
}

// draw answers a request for images with as many as it asks for.
func (m *Mock) draw(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Model  string `json:"model"`
		Prompt string `json:"prompt"`
		N      int    `json:"n"`
	}
	body, _ := io.ReadAll(r.Body)
	if err := json.Unmarshal(body, &request); err != nil {
		writeError(w, r, http.StatusBadRequest, "the body is not JSON: "+err.Error(), "invalid_json")
		return
	}
	if !m.serves(request.Model) {
		writeError(w, r, http.StatusNotFound, fmt.Sprintf("The model `%s` does not exist.", request.Model), "model_not_found")
		return
	}
	images := make([]any, max(request.N, 1))
	for index := range images {
		images[index] = picture(index, request.Prompt)
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"created": 1700000000, "data": images})
}

// edit answers an edit of images with one that says how much it was sent:
// the images, a mask, and the prompt.
func (m *Mock) edit(w http.ResponseWriter, r *http.Request) {
	reader, err := r.MultipartReader()
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "the body is not a form: "+err.Error(), "invalid_form")
		return
	}
	var (
		model, prompt     string
		images, maskBytes int64
		count             int
	)
	for {
		part, err := reader.NextPart()
		if err != nil {
			break
		}
		switch part.FormName() {
		case "model":
			value, _ := io.ReadAll(io.LimitReader(part, 1024))
			model = string(value)
		case "prompt":
			value, _ := io.ReadAll(io.LimitReader(part, 64<<10))
			prompt = string(value)
		case "image", "image[]":
			size, _ := io.Copy(io.Discard, part)
			images += size
			count++
		case "mask":
			maskBytes, _ = io.Copy(io.Discard, part)
		}
	}
	if !m.serves(model) {
		writeError(w, r, http.StatusNotFound, fmt.Sprintf("The model `%s` does not exist.", model), "model_not_found")
		return
	}
	description := fmt.Sprintf("%d bytes of %d images, a mask of %d bytes, edited as: %s", images, count, maskBytes, prompt)
	writeJSON(w, r, http.StatusOK, map[string]any{"created": 1700000000, "data": []any{picture(0, description)}})
}

var upgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

// realtime is a WebSocket that answers each message with an event that
// carries it.
func (m *Mock) realtime(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	conn.WriteJSON(map[string]any{"type": "session.created", "session": map[string]any{"model": r.URL.Query().Get("model")}}) // nolint: errcheck
	for {
		kind, message, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if kind != websocket.TextMessage {
			conn.WriteMessage(kind, message) // nolint: errcheck
			continue
		}
		conn.WriteJSON(map[string]any{"type": "response.done", "echo": json.RawMessage(message)}) // nolint: errcheck
	}
}
