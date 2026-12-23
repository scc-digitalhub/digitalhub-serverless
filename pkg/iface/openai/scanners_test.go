// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package openai

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"net/textproto"
	"strings"
	"testing"
)

func TestTheEventsOfAStreamAreRead(t *testing.T) {
	stream := ": a comment\n" +
		"event: response.created\r\ndata: {\"first\":1}\r\n\r\n" +
		"data:{\"no space\":2}\n\n" +
		"id: 7\ndata: " + strings.Repeat("x", 3000) + "\n\n" +
		"data: " + strings.Repeat("y", maxEventLine+10) + "\n\n" +
		"data: after the long one\n\n" +
		"data: [DONE]\n\n" +
		"data: not ended"
	want := []string{`{"first":1}`, `{"no space":2}`, strings.Repeat("x", 3000), "after the long one", "[DONE]"}
	for _, piece := range []int{1, 2, 7, 100, 4096, len(stream)} {
		var got []string
		scanner := &sseScanner{data: func(data []byte) { got = append(got, string(data)) }}
		for begin := 0; begin < len(stream); begin += piece {
			scanner.Write([]byte(stream[begin:min(begin+piece, len(stream))]))
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("In pieces of %d: got %d events %.200q", piece, len(got), got)
		}
		if cap(scanner.partial) > 2*maxEventLine {
			t.Errorf("The scanner holds %d bytes", cap(scanner.partial))
		}
	}
}

// form builds a multipart form: the parts in order, each a field or, with a
// file name, a file.
func form(t *testing.T, parts ...[3]string) (contentType string, body []byte) {
	t.Helper()
	var buffer bytes.Buffer
	writer := multipart.NewWriter(&buffer)
	for _, part := range parts {
		name, filename, content := part[0], part[1], part[2]
		if filename == "" {
			writer.WriteField(name, content) // nolint: errcheck
			continue
		}
		header := textproto.MIMEHeader{}
		header.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, name, filename))
		header.Set("Content-Type", "audio/wav")
		file, _ := writer.CreatePart(header)
		file.Write([]byte(content)) // nolint: errcheck
	}
	writer.Close()
	return writer.FormDataContentType(), buffer.Bytes()
}

func TestTheModelOfAFormIsRead(t *testing.T) {
	audio := strings.Repeat("\r\n--not the boundary\x00\xff audio ", 40000) // 1.2 MB that looks like delimiters
	cases := []struct {
		name  string
		parts [][3]string
		want  string
	}{
		{"before the file", [][3]string{{"model", "", "whisper-1"}, {"file", "speech.wav", audio}, {"language", "", "it"}}, "whisper-1"},
		{"after the file", [][3]string{{"file", "speech.wav", audio}, {"response_format", "", "json"}, {"model", "", "large-v3"}}, "large-v3"},
		{"a file named model", [][3]string{{"file", "model", audio[:100]}, {"model", "", "real"}}, "real"},
		{"a field whose name ends with model", [][3]string{{"the_model", "", "wrong"}, {"model", "", "right"}}, "right"},
		{"no model", [][3]string{{"file", "speech.wav", audio[:1000]}, {"language", "", "it"}}, ""},
		{"an empty model", [][3]string{{"model", "", ""}, {"file", "a.wav", "x"}}, ""},
		{"a model too long to be one", [][3]string{{"model", "", strings.Repeat("m", maxFieldValue+1)}}, ""},
		{"a value with a line break", [][3]string{{"prompt", "", "two\r\nlines"}, {"model", "", "m\r\nx"}}, "m\r\nx"},
	}
	for _, c := range cases {
		contentType, body := form(t, c.parts...)
		for _, piece := range []int{1, 3, 64, 1000, 32 << 10, len(body)} {
			if piece == 1 && len(body) > 100000 {
				continue
			}
			got, calls := "", 0
			scanner := newFormScanner(contentType, "model", func(value string) { got, calls = value, calls+1 })
			if scanner == nil {
				t.Fatalf("%s: no scanner for %s", c.name, contentType)
			}
			for begin := 0; begin < len(body); begin += piece {
				scanner.Write(body[begin:min(begin+piece, len(body))])
			}
			if got != c.want || calls > 1 {
				t.Errorf("%s, in pieces of %d: got %q in %d calls, want %q", c.name, piece, got, calls, c.want)
			}
			if cap(scanner.pending) > 4*maxPartHead+64<<10 {
				t.Errorf("%s: the scanner holds %d bytes", c.name, cap(scanner.pending))
			}
		}
	}
	for _, contentType := range []string{"", "application/json", "multipart/form-data", "multipart/mixed; boundary=x", "multipart/form-data; boundary"} {
		if newFormScanner(contentType, "model", func(string) {}) != nil {
			t.Errorf("A scanner for %q", contentType)
		}
	}
	// what is not a form does no harm
	scanner := newFormScanner("multipart/form-data; boundary=b", "model", func(string) { t.Error("found a model") })
	for _, junk := range []string{"", "--", "--b", "--b\r", "--b\r\n", "--b--", "\r\n--b\r\n\r\n", strings.Repeat("--b\r\n", 5000), strings.Repeat("x", 100000)} {
		scanner.Write([]byte(junk))
	}
}
