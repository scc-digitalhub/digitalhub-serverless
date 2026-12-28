// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
)

func described(attributes []attribute.KeyValue) map[string]string {
	found := map[string]string{}
	for _, kv := range attributes {
		found[string(kv.Key)] = kv.Value.Emit()
	}
	return found
}

func TestACaptureKeepsTheBeginningOfATextBody(t *testing.T) {
	capture := newCapture(RequestBody, "application/json; charset=utf-8", "", 16)
	for _, piece := range []string{`{"prompt":`, ` "a secret`, ` thing"}`} {
		capture.Write([]byte(piece))
	}
	got := described(capture.Attributes())
	want := map[string]string{
		"dh.request.body": `{"prompt": "a se`, "dh.request.body.size": "28", "dh.request.body.truncated": "true",
		"dh.request.content_type": "application/json; charset=utf-8",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("Got %v, want %v", got, want)
	}

	// a body that fits is whole, and not said to be cut
	whole := newCapture(ResponseBody, "text/plain", "", 100)
	whole.Write([]byte("short"))
	if got := described(whole.Attributes()); got["dh.response.body"] != "short" || got["dh.response.body.size"] != "5" || got["dh.response.body.truncated"] != "" {
		t.Errorf("Got %v", got)
	}
	// nothing is said of a body of which nothing was seen
	if got := newCapture(RequestBody, "application/json", "", 100).Attributes(); got != nil {
		t.Errorf("An empty body has %v", got)
	}
}

func TestACaptureIsNeverCutInsideACharacter(t *testing.T) {
	text := "caffè ☕ 東京 naïve"
	for max := 1; max <= len(text); max++ {
		capture := newCapture(RequestBody, "text/plain", "", max)
		capture.Write([]byte(text))
		kept := described(capture.Attributes())["dh.request.body"]
		if !utf8.ValidString(kept) || strings.ContainsRune(kept, utf8.RuneError) || !strings.HasPrefix(text, kept) || len(kept) > max || len(kept) < max-3 {
			t.Errorf("With %d bytes: %q", max, kept)
		}
	}
	// bytes that are not text at all are replaced, not passed on
	broken := newCapture(RequestBody, "text/plain", "", 100)
	broken.Write([]byte("ok \xff\xfe end"))
	if kept := described(broken.Attributes())["dh.request.body"]; !utf8.ValidString(kept) || !strings.HasPrefix(kept, "ok ") {
		t.Errorf("Got %q", kept)
	}
}

func TestACaptureCountsWhatItCannotShow(t *testing.T) {
	for _, c := range []struct {
		contentType, encoding, body string
		omitted                     string
	}{
		{"image/jpeg", "", "\xff\xd8\xff\xe0 jpeg", "binary"},
		{"application/octet-stream", "", "bytes", "binary"},
		{"multipart/form-data; boundary=x", "", "--x\r\n", "binary"},
		{"application/grpc+proto", "", "frame", "binary"},
		{"application/json", "gzip", "\x1f\x8b compressed", "compressed"},
		{"text/event-stream", "br", "compressed", "compressed"},
		{"", "", "\x00\x01\x02\xff no type and not text", "binary"},
		// text of several kinds, and what has no type and reads as text
		{"application/json", "identity", `{"a":1}`, ""},
		{"application/vnd.api+json", "", `{"a":1}`, ""},
		{"text/event-stream", "", "data: 1\n\n", ""},
		{"application/x-www-form-urlencoded", "", "a=1&b=2", ""},
		{"application/x-ndjson", "", "{}\n{}\n", ""},
		{"application/soap+xml", "", "<a/>", ""},
		{"", "", "no type, plain text", ""},
	} {
		capture := newCapture(ResponseBody, c.contentType, c.encoding, 1024)
		capture.Write([]byte(c.body))
		got := described(capture.Attributes())
		if got["dh.response.body.omitted"] != c.omitted || got["dh.response.body.size"] != fmt.Sprint(len(c.body)) {
			t.Errorf("%q %q: %v", c.contentType, c.encoding, got)
		}
		if kept, has := got["dh.response.body"]; (c.omitted == "") != has || (has && kept != c.body) {
			t.Errorf("%q %q: kept %q", c.contentType, c.encoding, kept)
		}
	}
	// messages that are counted without being shown
	counted := newCapture(RequestBody, "application/grpc", "", 1024)
	counted.Add(1000)
	counted.Add(234)
	if got := described(counted.Attributes()); got["dh.request.body.size"] != "1234" || got["dh.request.body.omitted"] != "binary" {
		t.Errorf("Got %v", got)
	}
	// also when their content type could have been text: nothing of them was shown
	for _, contentType := range []string{"application/grpc+json", ""} {
		unseen := newCapture(RequestBody, contentType, "", 1024)
		unseen.Add(77)
		if got := described(unseen.Attributes()); got["dh.request.body.omitted"] != "binary" || got["dh.request.body.truncated"] != "" || got["dh.request.body.size"] != "77" {
			t.Errorf("%q: %v", contentType, got)
		}
		if _, kept := described(unseen.Attributes())["dh.request.body"]; kept {
			t.Errorf("%q: a body is reported of which nothing was seen", contentType)
		}
	}
	// a part that is text in a body that is not: the part is kept, the rest
	// is counted, and a compressed body is counted only
	mixed := newCapture(RequestBody, "application/octet-stream", "", 1024)
	mixed.WriteText([]byte(`{"inputs":[]}`))
	mixed.Add(100)
	if got := described(mixed.Attributes()); got["dh.request.body"] != `{"inputs":[]}` || got["dh.request.body.size"] != "113" ||
		got["dh.request.body.truncated"] != "true" || got["dh.request.body.omitted"] != "" {
		t.Errorf("A text part followed by bytes: %v", got)
	}
	packed := newCapture(RequestBody, "application/octet-stream", "gzip", 1024)
	packed.WriteText([]byte("\x1f\x8b"))
	packed.Add(100)
	if got := described(packed.Attributes()); got["dh.request.body.omitted"] != "compressed" || got["dh.request.body"] != "" {
		t.Errorf("A compressed body with a text part: %v", got)
	}
}

func TestSeveralObserversOfOneBody(t *testing.T) {
	var none *Capture
	if Observers() != nil || Observers(nil, none) != nil {
		t.Error("No observer should be nil")
	}
	one := newCapture(RequestBody, "text/plain", "", 10)
	if Observers(nil, one, none) != BodyObserver(one) {
		t.Error("One observer should be itself")
	}
	other := newCapture(ResponseBody, "text/plain", "", 3)
	both := Observers(one, other)
	both.Write([]byte("hello"))
	got := described(both.Attributes())
	if got["dh.request.body"] != "hello" || got["dh.response.body"] != "hel" {
		t.Errorf("Got %v", got)
	}
}

// spanOf runs one call through a gateway and returns the attributes of its span.
func spanOf(t *testing.T, opts Options, workload core.Workload, ev *core.Event, sampler sdktrace.Sampler) map[string]string {
	t.Helper()
	spans := tracetest.NewSpanRecorder()
	opts.TracerProvider = sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans), sdktrace.WithSampler(sampler))
	gateway := newGateway(t, workload, opts)
	response, err := gateway.Invoke(context.Background(), testCall, ev)
	if err != nil {
		t.Fatal(err)
	}
	if response.Stream != nil {
		for range response.Stream {
		}
	}
	ended := spans.Ended()
	if len(ended) == 0 {
		return map[string]string{}
	}
	return described(ended[0].Attributes())
}

func TestTheBodiesOfAnEventAreCapturedWhenAsked(t *testing.T) {
	workload := &fakeWorkload{invoke: func(context.Context, *core.Event) (*core.Response, error) {
		return &core.Response{StatusCode: 200, ContentType: "application/json", Body: []byte(`{"answer": "forty-two"}`)}, nil
	}}
	event := func() *core.Event {
		return &core.Event{
			ID: "1", ContentType: "application/json", Body: []byte(`{"question": "the meaning"}`),
			Headers: map[string]string{"Authorization": "Bearer sk-secret", "Cookie": "session=abc"},
		}
	}

	// not unless asked
	off := spanOf(t, Options{}, workload, event(), sdktrace.AlwaysSample())
	for name := range off {
		if strings.Contains(name, "body") || strings.Contains(name, "content_type") {
			t.Errorf("Without content capture the span has %s", name)
		}
	}

	on := spanOf(t, Options{ContentCapture: true}, workload, event(), sdktrace.AlwaysSample())
	if on["dh.request.body"] != `{"question": "the meaning"}` || on["dh.response.body"] != `{"answer": "forty-two"}` ||
		on["dh.request.body.size"] != "27" || on["dh.response.content_type"] != "application/json" {
		t.Errorf("Span: %v", on)
	}
	// the headers are never part of it
	for name, value := range on {
		if strings.Contains(value, "sk-secret") || strings.Contains(value, "session=abc") {
			t.Errorf("The span has a credential in %s", name)
		}
	}

	// the cap is the one of the options
	capped := spanOf(t, Options{ContentCapture: true, ContentMaxBytes: 10}, workload, event(), sdktrace.AlwaysSample())
	if capped["dh.request.body"] != `{"question` || capped["dh.request.body.truncated"] != "true" || capped["dh.response.body"] != `{"answer":` {
		t.Errorf("Span: %v", capped)
	}

	// a frame of a camera is counted, not kept; and what a function compressed
	frames := &fakeWorkload{invoke: func(context.Context, *core.Event) (*core.Response, error) {
		return &core.Response{StatusCode: 200, ContentType: "application/json", Headers: map[string]string{"content-encoding": "gzip"}, Body: []byte("\x1f\x8b...")}, nil
	}}
	frame := spanOf(t, Options{ContentCapture: true}, frames, &core.Event{ID: "2", ContentType: "image/jpeg", Body: []byte("\xff\xd8 not text")}, sdktrace.AlwaysSample())
	if frame["dh.request.body.omitted"] != "binary" || frame["dh.request.body.size"] != "11" || frame["dh.request.body"] != "" ||
		frame["dh.response.body.omitted"] != "compressed" || frame["dh.response.body"] != "" {
		t.Errorf("Span: %v", frame)
	}
}

func TestAStreamedAnswerIsCapturedFromItsBeginning(t *testing.T) {
	workload := &fakeWorkload{invoke: func(context.Context, *core.Event) (*core.Response, error) {
		stream := make(chan []byte, 3)
		for _, chunk := range []string{"data: one\n\n", "data: two\n\n", "data: three\n\n"} {
			stream <- []byte(chunk)
		}
		close(stream)
		return &core.Response{StatusCode: 200, ContentType: "text/event-stream", Stream: stream}, nil
	}}
	span := spanOf(t, Options{ContentCapture: true, ContentMaxBytes: 20}, workload, &core.Event{ID: "1"}, sdktrace.AlwaysSample())
	if span["dh.response.body"] != "data: one\n\ndata: two" || span["dh.response.body.size"] != "35" || span["dh.response.body.truncated"] != "true" {
		t.Errorf("Span: %v", span)
	}
	if _, has := span["dh.request.body.size"]; has {
		t.Errorf("An event without a body has a request body: %v", span)
	}
}
