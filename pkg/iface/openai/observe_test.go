// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package openai

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
)

func attributesOf(attributes []attribute.KeyValue) map[string]string {
	found := map[string]string{}
	for _, kv := range attributes {
		found[string(kv.Key)] = kv.Value.Emit()
	}
	return found
}

// streamObserver is the observer of a stream, with a clock a test moves.
func streamObserver() (*responseObserver, *time.Duration) {
	began := time.Unix(1700000000, 0)
	elapsed := new(time.Duration)
	observer := newResponseObserver(began, &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}})
	observer.now = func() time.Time { return began.Add(*elapsed) }
	return observer, elapsed
}

func TestTheFirstTokenIsTheFirstEventWithOutput(t *testing.T) {
	// the responses API says that it began, long before it has anything to say
	observer, elapsed := streamObserver()
	for _, step := range []struct {
		at    time.Duration
		event string
	}{
		{10 * time.Millisecond, `event: response.created\ndata: {"type":"response.created","response":{"id":"r1","model":"m","usage":null}}`},
		{20 * time.Millisecond, `event: response.in_progress\ndata: {"type":"response.in_progress","response":{"id":"r1"}}`},
		{30 * time.Millisecond, `event: response.output_item.added\ndata: {"type":"response.output_item.added","item":{"type":"message","content":[]}}`},
		{900 * time.Millisecond, `event: response.output_text.delta\ndata: {"type":"response.output_text.delta","delta":"Hello"}`},
		{950 * time.Millisecond, `event: response.output_text.delta\ndata: {"type":"response.output_text.delta","delta":" there"}`},
		{990 * time.Millisecond, `event: response.completed\ndata: {"type":"response.completed","response":{"id":"r1","model":"m","usage":{"input_tokens":5,"output_tokens":2}}}`},
	} {
		*elapsed = step.at
		observer.Write([]byte(strings.ReplaceAll(step.event, `\n`, "\n") + "\n\n"))
	}
	if read := observer.summary(); read.firstData != 900*time.Millisecond || read.output != 2 || read.model != "m" {
		t.Errorf("Read %+v", read)
	}
	if got := attributesOf(observer.Attributes()); got["gen_ai.response.time_to_first_chunk"] != "0.9" {
		t.Errorf("Attributes: %v", got)
	}

	// a chat whose first chunk only names the role
	observer, elapsed = streamObserver()
	chunk := func(delta string) string {
		return `data: {"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":` + delta + `,"finish_reason":null}]}` + "\n\n"
	}
	for _, step := range []struct {
		at    time.Duration
		delta string
	}{
		{5 * time.Millisecond, `{"role":"assistant","content":""}`},
		{6 * time.Millisecond, `{"role": "assistant", "content": ""}`},
		{400 * time.Millisecond, `{"content":"Hi"}`},
		{450 * time.Millisecond, `{"content":"!"}`},
	} {
		*elapsed = step.at
		observer.Write([]byte(chunk(step.delta)))
	}
	if read := observer.summary(); read.firstData != 400*time.Millisecond {
		t.Errorf("First token of a chat at %s", read.firstData)
	}

	// what else counts as output
	for event, want := range map[string]bool{
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"f"}}]}}]}`:                    true,
		`{"choices":[{"delta":{"reasoning_content":"thinking"}}]}`:                                        true,
		`{"choices":[{"text":"once","finish_reason":null}]}`:                                              true,
		`{"choices":[{"text":"","finish_reason":null}]}`:                                                  false,
		`{"choices":[{"delta":{"content": "spaced"}}]}`:                                                   true,
		`{"choices":[{"delta":{"role":"assistant","content":"","refusal":""}}]}`:                          false,
		`{"choices":[{"delta":{"role":"assistant","content":""}},{"delta":{"content":"second choice"}}]}`: true,
		`{"type":"transcript.text.delta","delta":"hel"}`:                                                  true,
		`{"choices":[],"usage":{"prompt_tokens":1}}`:                                                      false,
		`[DONE]`: false,
		// however the engine spaces its JSON
		`{"choices":[{"delta":{"content" : "spaced twice"}}]}`:                  true,
		`{"choices":[{"delta":{"function_call": {"name":"f"}}}]}`:               true,
		`{"choices":[{"delta":{"tool_calls" : [ {"index":0}]}}]}`:               true,
		`{"choices":[{"delta":{"role":"assistant","tool_calls":[]}}]}`:          false,
		`{"choices":[{"delta":{"role":"assistant","content":null}}]}`:           false,
		`{"choices":[{"delta":{"content":"he said \"text\": \"x\""}}]}`:         true,
		`{"choices":[{"delta":{"role":"assistant","audio":{"id":"audio_1"}}}]}`: true,
		// An event with a type is read by its type alone. The one that says
		// a response was created repeats the request: its metadata and its
		// tools, with keys the client names.
		`{"type":"response.created","response":{"id":"r1","metadata":{"text":"a note","content":"x"},"tools":[{"type":"function","name":"speak","parameters":{"properties":{"audio":{"type":"string"}}}}]}}`: false,
		`{"response":{"metadata":{"text":"a note"}},"type":"response.in_progress"}`:                                         false,
		`{"type":"response.output_item.added","item":{"type":"message","content":[{"type":"output_text","text":"whole"}]}}`: false,
		`{"type":"response.function_call_arguments.delta","delta":"{"}`:                                                     true,
		`{"type":"response.audio.delta","delta":"UklGR"}`:                                                                   true,
		`{"sequence_number": 4, "type" : "response.output_text.delta", "delta": ""}`:                                        true,
	} {
		if got := carriesOutput([]byte(event)); got != want {
			t.Errorf("%s: output %v, want %v", event, got, want)
		}
	}

	// a stream in which nothing is recognised as output still has a first event
	observer, elapsed = streamObserver()
	*elapsed = 70 * time.Millisecond
	observer.Write([]byte("data: {\"something\": \"of another shape\"}\n\n"))
	if read := observer.summary(); read.firstData != 70*time.Millisecond {
		t.Errorf("First event at %s", read.firstData)
	}
}

func TestANullInARequestLeavesItsAttributeUnset(t *testing.T) {
	observer, _ := newRequestObserver("application/json", "")
	observer.Write([]byte(`{"model": "m", "stream": null, "max_tokens": null, "temperature":null, "max_completion_tokens" : null}`))
	if got := attributesOf(observer.Attributes()); fmt.Sprint(got) != "map[gen_ai.request.model:m]" {
		t.Errorf("Attributes: %v", got)
	}
	// and a model that is null is not a model
	observer, _ = newRequestObserver("application/json", "")
	observer.Write([]byte(`{"model": null, "stream": false, "temperature": 0}`))
	if got := attributesOf(observer.Attributes()); fmt.Sprint(got) != "map[gen_ai.request.stream:false gen_ai.request.temperature:0]" {
		t.Errorf("Attributes: %v", got)
	}
}

func TestTheUsageOfAnEventTooLongToKeepIsRead(t *testing.T) {
	// the last event of a response repeats all of it: its text, its tools, an image
	output := strings.Repeat("generated text and so on. ", 14000) // 364 KB
	completed := `event: response.completed` + "\n" +
		`data: {"type":"response.completed","response":{"id":"resp_9","model":"big-model","output":[{"type":"message","content":[{"type":"output_text","text":"` + output +
		`"}]}],"usage":{"input_tokens":12,"output_tokens":7000,"total_tokens":7012}}}` + "\n\n"
	if len(completed) < maxEventLine {
		t.Fatal("the event of the test is not long enough")
	}
	stream := `data: {"type":"response.created","response":{"id":"resp_9","model":"","usage":null}}` + "\n\n" +
		`data: {"type":"response.output_text.delta","delta":"generated"}` + "\n\n" + completed +
		// and a chat chunk after it, as long, with the usage of the chat API
		`data: {"id":"c2","choices":[{"delta":{"content":"` + output + `"}}],"usage":{"prompt_tokens":3,"completion_tokens":9}}` + "\r\n\r\n" +
		`: a comment as long as that ` + output + "\n" + `data: [DONE]` + "\n\n"
	for _, piece := range []int{1 << 10, 7919, 64 << 10, 300 << 10, len(stream)} {
		observer, _ := streamObserver()
		for begin := 0; begin < len(stream); begin += piece {
			observer.Write([]byte(stream[begin:min(begin+piece, len(stream))]))
		}
		read := observer.summary()
		got := attributesOf(observer.Attributes())
		// the last usage read is the chat one; the model and the id are those of the response
		if read.input != 3 || read.output != 9 || got["gen_ai.response.id"] != "c2" || got["gen_ai.response.model"] != "big-model" {
			t.Errorf("In pieces of %d: %+v, %v", piece, read, got)
		}
		if cap(observer.sse.partial) > 2*maxEventLine || len(observer.skips()) != 0 {
			t.Errorf("In pieces of %d: the scanner holds %d bytes, skipped %v", piece, cap(observer.sse.partial), observer.skips())
		}
	}
	// only the response: its usage in the names of that API
	observer, _ := streamObserver()
	observer.Write([]byte(completed))
	if read := observer.summary(); read.input != 12 || read.output != 7000 || read.model != "big-model" {
		t.Errorf("Read %+v", read)
	}
}

func TestALongEventKeepsWhatWasRead(t *testing.T) {
	text := strings.Repeat("a long answer in one chunk. ", 12000) // 336 KB
	if len(text) < maxEventLine {
		t.Fatal("the event of the test is not long enough")
	}
	// a last chunk that is long, names no model, and says why the choice ended
	stream := `data: {"id":"c1","model":"m","choices":[{"delta":{"role":"assistant"}}]}` + "\n\n" +
		`data: {"id":"","model":"","choices":[{"delta":{"content":"` + text + `"},"finish_reason":"length"},{"delta":{},"finish_reason":null}],"usage":{"prompt_tokens":2,"completion_tokens":5}}` + "\n\n" +
		`data: [DONE]` + "\n\n"
	// However the stream is cut: the first cuts are inside the "data:" of
	// the long event, which is then known for data only with what follows.
	long := strings.Index(stream, `data: {"id":""`)
	check := func(observer *responseObserver, cut, piece int) {
		t.Helper()
		read := observer.summary()
		got := attributesOf(observer.Attributes())
		if got["gen_ai.response.id"] != "c1" || got["gen_ai.response.model"] != "m" || got["gen_ai.response.finish_reasons"] != `["length"]` ||
			read.input != 2 || read.output != 5 || len(observer.skips()) != 0 {
			t.Errorf("Cut at %d, then pieces of %d: %+v, %v, skipped %v", cut, piece, read, got, observer.skips())
		}
	}
	for _, first := range []int{long + 1, long + 2, long + 3, long + 4, long + 5, long + 6, long, 1 << 10, len(stream)} {
		// the rest in one piece, with the end of the line in it, and in several
		for _, piece := range []int{len(stream), 300 << 10} {
			observer, _ := streamObserver()
			observer.Write([]byte(stream[:first]))
			for begin := first; begin < len(stream); begin += piece {
				observer.Write([]byte(stream[begin:min(begin+piece, len(stream))]))
			}
			check(observer, first-long, piece)
		}
	}
}

func TestAnEventInSeveralLinesIsCountedAsNotRead(t *testing.T) {
	observer, _ := streamObserver()
	observer.Write([]byte("data: {\"id\":\"a\",\ndata: \"model\":\"m\"}\n\ndata: {\"id\":\"b\"}\n\n"))
	if got := observer.skips(); fmt.Sprint(got) != "[split_event]" {
		t.Errorf("Skipped: %v", got)
	}
	whole, _ := streamObserver()
	whole.Write([]byte("data: {\"id\":\"a\"}\n\ndata: {\"id\":\"b\"}\n\n"))
	if got := whole.skips(); len(got) != 0 {
		t.Errorf("Skipped: %v", got)
	}
}

func TestAnAnswerOfEmbeddingsCostsLittleToRead(t *testing.T) {
	// 200 vectors of 1536 numbers: three megabytes in which nothing is looked for
	var answer strings.Builder
	answer.WriteString(`{"object":"list","data":[`)
	for index := range 200 {
		if index > 0 {
			answer.WriteByte(',')
		}
		answer.WriteString(`{"object":"embedding","index":` + fmt.Sprint(index) + `,"embedding":[`)
		for at := range 1536 {
			if at > 0 {
				answer.WriteByte(',')
			}
			answer.WriteString("-0.0123456789")
		}
		answer.WriteString("]}")
	}
	answer.WriteString(`],"model":"embedder","usage":{"prompt_tokens":4096,"total_tokens":4096}}`)
	document := []byte(answer.String())
	var found []string
	allocations := testing.AllocsPerRun(3, func() {
		found = found[:0]
		scanner := newJSONScanner(func(path string, raw []byte) { found = append(found, path+"="+string(raw)) }, "id", "model", "usage", "choices.[].finish_reason")
		for begin := 0; begin < len(document); begin += 32 << 10 {
			scanner.Write(document[begin:min(begin+32<<10, len(document))])
		}
	})
	if fmt.Sprint(found) != `[model="embedder" usage={"prompt_tokens":4096,"total_tokens":4096}]` {
		t.Errorf("Found %v", found)
	}
	if allocations > 1000 {
		t.Errorf("%v allocations to read an answer of embeddings", allocations)
	}
}
