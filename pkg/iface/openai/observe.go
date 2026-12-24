// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package openai

import (
	"bytes"
	"encoding/json"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
)

// The attributes of the OpenTelemetry semantic conventions for generative
// AI, as of version 1.41.0 of the conventions, where they are still marked
// as in development. They are written out here, in one place, so that the
// version the gateway follows changes on purpose and not with a dependency.
const (
	attrOperationName   = "gen_ai.operation.name"
	attrProviderName    = "gen_ai.provider.name"
	attrRequestModel    = "gen_ai.request.model"
	attrRequestStream   = "gen_ai.request.stream"
	attrRequestMaxToken = "gen_ai.request.max_tokens"
	attrRequestTemp     = "gen_ai.request.temperature"
	attrResponseModel   = "gen_ai.response.model"
	attrResponseID      = "gen_ai.response.id"
	attrFinishReasons   = "gen_ai.response.finish_reasons"
	attrInputTokens     = "gen_ai.usage.input_tokens"
	attrOutputTokens    = "gen_ai.usage.output_tokens"
	attrTokenType       = "gen_ai.token.type"
	attrFirstChunk      = "gen_ai.response.time_to_first_chunk"
	attrErrorType       = "error.type"
)

// requestObserver reads what a request says of itself: the model it asks
// for, and whether it asks for a stream.
type requestObserver struct {
	mu   sync.Mutex
	json *jsonScanner
	form *formScanner

	model       string
	stream      *bool
	maxTokens   *int64
	temperature *float64
}

// newRequestObserver returns nil for a body that is neither JSON nor a form.
func newRequestObserver(contentType string) *requestObserver {
	observer := &requestObserver{}
	mediaType, _, _ := mime.ParseMediaType(contentType)
	switch {
	case mediaType == "application/json" || strings.HasSuffix(mediaType, "+json"):
		observer.json = newJSONScanner(observer.value, "model", "stream", "temperature", "max_tokens", "max_completion_tokens", "max_output_tokens")
	case mediaType == "multipart/form-data":
		observer.form = newFormScanner(contentType, "model", func(value string) { observer.model = value })
		if observer.form == nil {
			return nil
		}
	default:
		return nil
	}
	return observer
}

// Write implements pipeline.BodyObserver. The body is read by the connection
// to the workload, which is another goroutine than the one that asks for the
// attributes.
func (o *requestObserver) Write(p []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.json != nil {
		o.json.Write(p)
	} else {
		o.form.Write(p)
	}
}

func (o *requestObserver) value(path string, raw []byte) {
	switch path {
	case "model":
		json.Unmarshal(raw, &o.model) // nolint: errcheck
	case "stream":
		var stream bool
		if json.Unmarshal(raw, &stream) == nil {
			o.stream = &stream
		}
	case "temperature":
		var temperature float64
		if json.Unmarshal(raw, &temperature) == nil {
			o.temperature = &temperature
		}
	default: // the three names of the same limit
		var tokens int64
		if json.Unmarshal(raw, &tokens) == nil {
			o.maxTokens = &tokens
		}
	}
}

// Attributes implements pipeline.BodyObserver.
func (o *requestObserver) Attributes() []attribute.KeyValue {
	o.mu.Lock()
	defer o.mu.Unlock()
	var attributes []attribute.KeyValue
	if o.model != "" {
		attributes = append(attributes, attribute.String(attrRequestModel, o.model))
	}
	if o.stream != nil {
		attributes = append(attributes, attribute.Bool(attrRequestStream, *o.stream))
	}
	if o.maxTokens != nil {
		attributes = append(attributes, attribute.Int64(attrRequestMaxToken, *o.maxTokens))
	}
	if o.temperature != nil {
		attributes = append(attributes, attribute.Float64(attrRequestTemp, *o.temperature))
	}
	return attributes
}

// usage is the token count of an answer, with the names of the chat and
// embeddings APIs and those of the responses API.
type usage struct {
	PromptTokens     *int64 `json:"prompt_tokens"`
	CompletionTokens *int64 `json:"completion_tokens"`
	InputTokens      *int64 `json:"input_tokens"`
	OutputTokens     *int64 `json:"output_tokens"`
}

// streamEvent is what is read of an event of a stream: a chunk of the chat
// and completions APIs, or an event of the responses API, which wraps the
// response.
type streamEvent struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Usage   *usage `json:"usage"`
	Choices []struct {
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Response *struct {
		ID    string `json:"id"`
		Model string `json:"model"`
		Usage *usage `json:"usage"`
	} `json:"response"`
}

// responseObserver reads what an answer says: which model gave it, why it
// ended, how many tokens it used, and when its first content came.
type responseObserver struct {
	mu    sync.Mutex
	began time.Time // of the request
	now   func() time.Time

	json *jsonScanner
	sse  *sseScanner
	// skipped is why the body is not read, or empty.
	skipped string

	firstByte    time.Duration
	firstData    time.Duration // of a stream: its first event
	events       int
	id, model    string
	reasons      []string
	input        int64
	output       int64
	hasInput     bool
	hasOutput    bool
	parsedHeader bool // the id and the model of a stream were read
	answered     bool // the status is a success: the body is an answer
}

func newResponseObserver(began time.Time, response *http.Response) *responseObserver {
	observer := &responseObserver{began: began, now: time.Now}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return observer // the body is an error, not an answer
	}
	observer.answered = true
	// A compressed body is relayed as it is, and reading it would mean
	// decompressing a copy.
	if encoding := response.Header.Get("Content-Encoding"); encoding != "" && !strings.EqualFold(encoding, "identity") {
		observer.skipped = "compressed"
		return observer
	}
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	switch {
	case mediaType == "text/event-stream":
		observer.sse = &sseScanner{data: observer.event}
	case mediaType == "application/json" || strings.HasSuffix(mediaType, "+json"):
		observer.json = newJSONScanner(observer.value, "id", "model", "usage", "choices.[].finish_reason")
	}
	return observer
}

// Write implements pipeline.BodyObserver.
func (o *responseObserver) Write(p []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.firstByte == 0 {
		o.firstByte = max(o.now().Sub(o.began), 1)
	}
	switch {
	case o.sse != nil:
		o.sse.Write(p)
	case o.json != nil:
		o.json.Write(p)
	}
}

// value takes a value of a JSON answer.
func (o *responseObserver) value(path string, raw []byte) {
	switch path {
	case "id":
		json.Unmarshal(raw, &o.id) // nolint: errcheck
	case "model":
		json.Unmarshal(raw, &o.model) // nolint: errcheck
	case "usage":
		var counted usage
		if json.Unmarshal(raw, &counted) == nil {
			o.count(&counted)
		}
	case "choices.[].finish_reason":
		var reason string
		if json.Unmarshal(raw, &reason) == nil && reason != "" {
			o.reasons = append(o.reasons, reason)
		}
	}
}

var (
	usageMarks  = [][]byte{[]byte(`"usage":{`), []byte(`"usage": {`)}
	finishMarks = [][]byte{[]byte(`"finish_reason":"`), []byte(`"finish_reason": "`)}
)

func containsAny(data []byte, marks [][]byte) bool {
	for _, mark := range marks {
		if bytes.Contains(data, mark) {
			return true
		}
	}
	return false
}

// event takes the data of an event of a stream. The first one is decoded,
// for the id and the model; after it only the events that carry a usage or
// the reason a choice ended, which a search of the bytes finds.
func (o *responseObserver) event(data []byte) {
	if o.firstData == 0 {
		o.firstData = max(o.now().Sub(o.began), 1)
	}
	if len(data) == 0 || data[0] != '{' {
		return // [DONE], or not JSON
	}
	o.events++
	if o.parsedHeader && !containsAny(data, usageMarks) && !containsAny(data, finishMarks) {
		return
	}
	var event streamEvent
	if json.Unmarshal(data, &event) != nil {
		return
	}
	id, model, counted := event.ID, event.Model, event.Usage
	if event.Response != nil {
		id, model, counted = event.Response.ID, event.Response.Model, event.Response.Usage
	}
	if id != "" {
		o.id = id
	}
	if model != "" {
		o.model = model
	}
	o.parsedHeader = o.parsedHeader || id != "" || model != ""
	if counted != nil {
		o.count(counted)
	}
	for _, choice := range event.Choices {
		if choice.FinishReason != nil && *choice.FinishReason != "" {
			o.reasons = append(o.reasons, *choice.FinishReason)
		}
	}
}

func (o *responseObserver) count(counted *usage) {
	for _, tokens := range []*int64{counted.InputTokens, counted.PromptTokens} {
		if tokens != nil {
			o.input, o.hasInput = *tokens, true
			break
		}
	}
	for _, tokens := range []*int64{counted.OutputTokens, counted.CompletionTokens} {
		if tokens != nil {
			o.output, o.hasOutput = *tokens, true
			break
		}
	}
}

// Attributes implements pipeline.BodyObserver.
func (o *responseObserver) Attributes() []attribute.KeyValue {
	o.mu.Lock()
	defer o.mu.Unlock()
	var attributes []attribute.KeyValue
	if o.id != "" {
		attributes = append(attributes, attribute.String(attrResponseID, o.id))
	}
	if o.model != "" {
		attributes = append(attributes, attribute.String(attrResponseModel, o.model))
	}
	if len(o.reasons) > 0 {
		attributes = append(attributes, attribute.StringSlice(attrFinishReasons, o.reasons))
	}
	if o.hasInput {
		attributes = append(attributes, attribute.Int64(attrInputTokens, o.input))
	}
	if o.hasOutput {
		attributes = append(attributes, attribute.Int64(attrOutputTokens, o.output))
	}
	// when the answer began: the first event of a stream, or the first byte
	// of a body that is neither a stream nor JSON, as generated audio is
	switch {
	case o.sse != nil && o.firstData > 0:
		attributes = append(attributes, attribute.Float64(attrFirstChunk, o.firstData.Seconds()))
	case o.sse == nil && o.json == nil && o.skipped == "" && o.firstByte > 0 && o.answered:
		attributes = append(attributes, attribute.Float64(attrFirstChunk, o.firstByte.Seconds()))
	}
	return attributes
}

// summary is what the metrics need of an answer.
type summary struct {
	model     string
	streamed  bool
	firstData time.Duration
	input     int64
	output    int64
	hasInput  bool
	hasOutput bool
}

func (o *responseObserver) summary() summary {
	o.mu.Lock()
	defer o.mu.Unlock()
	return summary{
		model: o.model, streamed: o.sse != nil, firstData: o.firstData,
		input: o.input, output: o.output, hasInput: o.hasInput, hasOutput: o.hasOutput,
	}
}
