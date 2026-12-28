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

// newRequestObserver returns nil for a body that is not read: one that is
// neither JSON nor a form or, with skipped saying so, one that is compressed.
func newRequestObserver(contentType, contentEncoding string) (observer *requestObserver, skipped string) {
	if contentEncoding != "" && !strings.EqualFold(contentEncoding, "identity") {
		return nil, skippedCompressed
	}
	observer = &requestObserver{}
	mediaType, _, _ := mime.ParseMediaType(contentType)
	switch {
	case mediaType == "application/json" || strings.HasSuffix(mediaType, "+json"):
		observer.json = newJSONScanner(observer.value, "model", "stream", "temperature", "max_tokens", "max_completion_tokens", "max_output_tokens")
	case mediaType == "multipart/form-data":
		observer.form = newFormScanner(contentType, "model", func(value string) { observer.model = value })
		if observer.form == nil {
			return nil, ""
		}
	default:
		return nil, ""
	}
	return observer, ""
}

// Why a body, or a part of it, was not read: the values of the reason of
// dh.gateway.observe.skipped.
const (
	skippedCompressed = "compressed"
	// an event of a stream with several data lines, which are read one by one
	skippedSplitEvent = "split_event"
)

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
	// a null says nothing, and is not the zero of its type
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return
	}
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

	firstByte time.Duration
	// of a stream: its first event, and the first one that carries output.
	// Before that one, an engine may send what says only that it has begun.
	firstData   time.Duration
	firstOutput time.Duration
	// the scanner of a line of the stream that is too long to keep
	long         *jsonScanner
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
		observer.skipped = skippedCompressed
		return observer
	}
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	switch {
	case mediaType == "text/event-stream":
		observer.sse = &sseScanner{data: observer.event, long: observer.longEvent}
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

// What says that a chunk of a chat or of a completion carries output: one of
// these keys with a text that is not empty, with a call of a tool, or with
// audio.
var (
	outputTexts   = [][]byte{[]byte(`"content"`), []byte(`"text"`), []byte(`"reasoning_content"`), []byte(`"reasoning"`), []byte(`"refusal"`)}
	outputObjects = [][]byte{[]byte(`"function_call"`), []byte(`"audio"`)}
	outputCalls   = []byte(`"tool_calls"`)
)

const jsonSpace = " \t\r\n"

// eventType reads the type of an event: the "type" at the top of its data,
// which the events of the responses API and of the other typed streams
// have, and the chunks of a chat or of a completion do not.
func eventType(data []byte) (kind string, typed bool) {
	scanner := newJSONScanner(func(_ string, raw []byte) {
		typed = json.Unmarshal(raw, &kind) == nil
	}, "type")
	scanner.Write(data)
	return kind, typed
}

// valueOf finds each place where key is followed by a colon, and reports
// whether is holds for what comes after one of them, white space aside.
func valueOf(data, key []byte, is func(value []byte) bool) bool {
	for rest := data; ; {
		at := bytes.Index(rest, key)
		if at < 0 {
			return false
		}
		rest = rest[at+len(key):]
		value := bytes.TrimLeft(rest, jsonSpace)
		if len(value) == 0 || value[0] != ':' {
			continue
		}
		if is(bytes.TrimLeft(value[1:], jsonSpace)) {
			return true
		}
	}
}

// carriesOutput reports whether the data of an event has something the
// model generated, as opposed to an event that only says the answer began.
//
// An event that has a type says so with it: it carries output when the type
// ends with "delta". What else it holds is not looked at: the event that
// says a response was created repeats the request, with its metadata and
// its tools, whose keys are the client's to name. A chunk without a type is
// read for its keys.
func carriesOutput(data []byte) bool {
	if kind, typed := eventType(data); typed {
		return strings.HasSuffix(kind, "delta")
	}
	// a text that is not the empty one
	text := func(value []byte) bool { return len(value) > 1 && value[0] == '"' && value[1] != '"' }
	for _, key := range outputTexts {
		if valueOf(data, key, text) {
			return true
		}
	}
	object := func(value []byte) bool { return len(value) > 0 && value[0] == '{' }
	for _, key := range outputObjects {
		if valueOf(data, key, object) {
			return true
		}
	}
	// a list of calls that is not the empty one
	return valueOf(data, outputCalls, func(value []byte) bool {
		if len(value) == 0 || value[0] != '[' {
			return false
		}
		value = bytes.TrimLeft(value[1:], jsonSpace)
		return len(value) > 0 && value[0] == '{'
	})
}

// noteEvent takes the time of an event of a stream.
func (o *responseObserver) noteEvent(data []byte) {
	if o.firstData == 0 {
		o.firstData = max(o.now().Sub(o.began), 1)
	}
	if o.firstOutput == 0 && carriesOutput(data) {
		o.firstOutput = max(o.now().Sub(o.began), 1)
	}
}

// longEvent takes, piece by piece, the data of an event that is too long to
// keep: the last event of a response, which repeats the whole of it. Its
// usage, its model, its id and why its choices ended are read as the pieces
// pass.
func (o *responseObserver) longEvent(piece []byte, first, last bool) {
	if first {
		o.noteEvent(piece)
		o.long = newJSONScanner(o.longValue, "id", "model", "usage", "choices.[].finish_reason",
			"response.id", "response.model", "response.usage")
	}
	if o.long != nil {
		o.long.Write(piece)
	}
	if last {
		o.long = nil
	}
}

func (o *responseObserver) longValue(path string, raw []byte) {
	// as for an event that is kept: a value that is empty, or not a text,
	// does not take the place of one that was read
	text := func() string {
		var value string
		json.Unmarshal(raw, &value) // nolint: errcheck
		return value
	}
	switch strings.TrimPrefix(path, "response.") {
	case "id":
		if id := text(); id != "" {
			o.id = id
		}
	case "model":
		if model := text(); model != "" {
			o.model = model
		}
	case "choices.[].finish_reason":
		if reason := text(); reason != "" {
			o.reasons = append(o.reasons, reason)
		}
	case "usage":
		var counted usage
		if json.Unmarshal(raw, &counted) == nil {
			o.count(&counted)
		}
	}
}

// event takes the data of an event of a stream. The first one is decoded,
// for the id and the model; after it only the events that carry a usage or
// the reason a choice ended, which a search of the bytes finds.
func (o *responseObserver) event(data []byte) {
	o.noteEvent(data)
	if len(data) == 0 || data[0] != '{' {
		return // [DONE], or not JSON
	}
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
	case o.sse != nil && o.first() > 0:
		attributes = append(attributes, attribute.Float64(attrFirstChunk, o.first().Seconds()))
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

// first is when the answer of a stream began: at its first event with
// output or, for a stream in which none was recognised, at its first event.
func (o *responseObserver) first() time.Duration {
	if o.firstOutput > 0 {
		return o.firstOutput
	}
	return o.firstData
}

// skips returns why parts of the body were not read.
func (o *responseObserver) skips() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	var reasons []string
	if o.skipped != "" {
		reasons = append(reasons, o.skipped)
	}
	if o.sse != nil && o.sse.split {
		reasons = append(reasons, skippedSplitEvent)
	}
	return reasons
}

func (o *responseObserver) summary() summary {
	o.mu.Lock()
	defer o.mu.Unlock()
	return summary{
		model: o.model, streamed: o.sse != nil, firstData: o.first(),
		input: o.input, output: o.output, hasInput: o.hasInput, hasOutput: o.hasOutput,
	}
}
