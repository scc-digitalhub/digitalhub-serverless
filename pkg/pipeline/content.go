// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"mime"
	"strings"
	"sync"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
)

// Content capture puts the beginning of the bodies of a call on its span. It
// is off unless Options.ContentCapture is set: bodies hold what users send
// and what they are answered, prompts and personal data among it, and a trace
// backend is not where that is expected to be. Headers are never captured, so
// credentials stay out of the traces whatever this is set to.

// DefaultContentMaxBytes is how much of each body is kept when the options
// do not say.
const DefaultContentMaxBytes = 8 << 10

// Direction says which body of a call a capture is of.
type Direction string

// The two bodies of a call.
const (
	RequestBody  Direction = "request"
	ResponseBody Direction = "response"
)

// Reasons a body is counted and not kept.
const (
	omittedCompressed = "compressed"
	omittedBinary     = "binary"
)

// ContentCapturer is a pipeline that can capture the bodies of the calls it
// is given. An interface that relays a body asks for a capture of it, shows
// it the bytes as they pass, and gives it to the pipeline as an observer of
// the call, alone or with its own through Observers.
type ContentCapturer interface {
	// CaptureBody returns the capture of a body with the given content type
	// and content encoding, or nil when content is not captured.
	CaptureBody(direction Direction, contentType, contentEncoding string) *Capture
}

// Capture keeps the beginning of one body, as text, and counts the whole of
// it. A body that is not text is counted only: one that is compressed, or
// whose content type is not a textual one. It is a BodyObserver.
type Capture struct {
	prefix      string // "dh.request.body"
	typeKey     string // "dh.request.content_type"
	contentType string
	max         int

	mu      sync.Mutex
	omitted string // why the content is not kept, or empty
	// undecided: the body has no content type, and is text if it reads as text
	undecided bool
	// text: a part of the body was shown as text, whatever the rest is
	text bool
	kept []byte
	size int64
}

var _ BodyObserver = (*Capture)(nil)

func newCapture(direction Direction, contentType, contentEncoding string, max int) *Capture {
	c := &Capture{
		prefix: "dh." + string(direction) + ".body", typeKey: "dh." + string(direction) + ".content_type",
		contentType: contentType, max: max,
	}
	mediaType, _, _ := mime.ParseMediaType(contentType)
	switch {
	case contentEncoding != "" && !strings.EqualFold(contentEncoding, "identity"):
		c.omitted = omittedCompressed
	case contentType == "":
		c.undecided = true
	case !textual(mediaType):
		c.omitted = omittedBinary
	}
	return c
}

// textual reports whether a media type is one whose bytes are text.
func textual(mediaType string) bool {
	switch {
	case strings.HasPrefix(mediaType, "text/"),
		strings.HasSuffix(mediaType, "+json"), strings.HasSuffix(mediaType, "+xml"):
		return true
	}
	switch mediaType {
	case "application/json", "application/x-ndjson", "application/jsonl", "application/xml",
		"application/x-www-form-urlencoded", "application/yaml", "application/x-yaml":
		return true
	}
	return false
}

// Write implements BodyObserver: it keeps what still fits, and counts.
func (c *Capture) Write(p []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.size += int64(len(p))
	if c.omitted != "" {
		return
	}
	if room := c.max - len(c.kept); room > 0 {
		c.kept = append(c.kept, p[:min(len(p), room)]...)
	}
}

// WriteText is Write for a part of a body that is text whatever the content
// type of the whole says: the JSON at the start of a body whose tensors
// follow as bytes. It is kept, and what follows is given to Add. A compressed
// body is counted only, as ever.
func (c *Capture) WriteText(p []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.size += int64(len(p))
	if c.omitted == omittedCompressed {
		return
	}
	c.omitted, c.undecided, c.text = "", false, true
	if room := c.max - len(c.kept); room > 0 {
		c.kept = append(c.kept, p[:min(len(p), room)]...)
	}
}

// Add counts bytes of the body that are not shown to the capture: those of a
// body that is not kept anyway, such as the messages of a gRPC call, or
// those that follow a part given to WriteText.
func (c *Capture) Add(bytes int) {
	c.mu.Lock()
	c.size += int64(bytes)
	// what is counted without being shown is not kept, whatever its content
	// type says it could have been
	if c.omitted == "" && !c.text {
		c.omitted = omittedBinary
	}
	c.mu.Unlock()
}

// Attributes implements BodyObserver. A body of which nothing was seen has
// no attributes.
func (c *Capture) Attributes() []attribute.KeyValue {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.size == 0 {
		return nil
	}
	attributes := []attribute.KeyValue{attribute.Int64(c.prefix+".size", c.size)}
	if c.contentType != "" {
		attributes = append(attributes, attribute.String(c.typeKey, c.contentType))
	}
	omitted, kept := c.omitted, c.kept
	truncated := c.size > int64(len(kept))
	if omitted == "" {
		if truncated {
			// not in the middle of a character
			for cut := 0; cut < utf8.UTFMax && len(kept) > 0; cut++ {
				if last, size := utf8.DecodeLastRune(kept); last != utf8.RuneError || size != 1 {
					break
				}
				kept = kept[:len(kept)-1]
			}
		}
		if c.undecided && !utf8.Valid(kept) {
			omitted = omittedBinary
		}
	}
	if omitted != "" {
		return append(attributes, attribute.String(c.prefix+".omitted", omitted))
	}
	attributes = append(attributes, attribute.String(c.prefix, strings.ToValidUTF8(string(kept), "\uFFFD")))
	if truncated {
		attributes = append(attributes, attribute.Bool(c.prefix+".truncated", true))
	}
	return attributes
}

// observers is several observers of one body.
type observers []BodyObserver

func (o observers) Write(p []byte) {
	for _, observer := range o {
		observer.Write(p)
	}
}

func (o observers) Attributes() []attribute.KeyValue {
	var attributes []attribute.KeyValue
	for _, observer := range o {
		attributes = append(attributes, observer.Attributes()...)
	}
	return attributes
}

// Observers returns one observer that shows a body to each of the given
// ones, leaving out those that are nil; nil when none is left.
func Observers(given ...BodyObserver) BodyObserver {
	var present observers
	for _, observer := range given {
		// a nil capture is a nil pointer in an interface that is not nil
		if capture, isCapture := observer.(*Capture); isCapture && capture == nil {
			continue
		}
		if observer != nil {
			present = append(present, observer)
		}
	}
	switch len(present) {
	case 0:
		return nil
	case 1:
		return present[0]
	}
	return present
}

// header returns the value of a header in the headers of an event or of a
// response, whose names are written as they came.
func header(headers map[string]string, name string) string {
	if value, found := headers[name]; found {
		return value
	}
	for candidate, value := range headers {
		if strings.EqualFold(candidate, name) {
			return value
		}
	}
	return ""
}
