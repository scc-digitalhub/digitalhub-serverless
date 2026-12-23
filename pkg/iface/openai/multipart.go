// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package openai

import (
	"bytes"
	"mime"
)

// Bounds of what a form scanner holds: the head of a part and the value of
// the field it looks for.
const (
	maxPartHead   = 8 << 10
	maxFieldValue = 256
)

// formScanner reads a multipart form as it passes and gives the value of one
// field. The parts are found by their delimiter; the content of the others,
// an audio file for one, is searched for the next delimiter and not kept.
// After the field it reads nothing more.
type formScanner struct {
	field     []byte // name="<field>"
	delimiter []byte // CR LF "--" boundary
	found     func(value string)

	state   formState
	pending []byte // the end of the last piece, when what is looked for may straddle
}

type formState int

const (
	formStart formState = iota // before the first delimiter
	formAfterDelimiter
	formHead
	formValue
	formSkip
	formDone
)

// newFormScanner returns nil when the content type is not a multipart form
// with a boundary.
func newFormScanner(contentType, field string, found func(value string)) *formScanner {
	mediaType, parameters, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "multipart/form-data" || parameters["boundary"] == "" {
		return nil
	}
	return &formScanner{
		field:     []byte(`name="` + field + `"`),
		delimiter: []byte("\r\n--" + parameters["boundary"]),
		found:     found,
	}
}

func (s *formScanner) Write(p []byte) {
	if s.state == formDone {
		return
	}
	data := p
	if len(s.pending) > 0 {
		data = append(s.pending, p...)
	}
	for s.state != formDone {
		var consumed int
		var more bool
		switch s.state {
		case formStart:
			// the first delimiter has no line break before it
			first := s.delimiter[2:]
			if at := bytes.Index(data, first); at >= 0 {
				consumed, more, s.state = at+len(first), true, formAfterDelimiter
			} else {
				consumed = max(len(data)-len(first)+1, 0)
			}
		case formAfterDelimiter:
			switch {
			case len(data) < 2:
			case data[0] == '-' && data[1] == '-':
				s.state = formDone // the end of the form
			default:
				// CR LF, after optional padding: the head of a part follows
				if at := bytes.Index(data, []byte("\r\n")); at >= 0 {
					consumed, more, s.state = at+2, true, formHead
				} else if len(data) > maxPartHead {
					s.state = formDone
				}
			}
		case formHead:
			at := bytes.Index(data, []byte("\r\n\r\n"))
			switch {
			case at >= 0:
				s.state = formSkip
				if s.names(data[:at]) {
					s.state = formValue
				}
				// the line break that ends the head also begins the
				// delimiter of an empty part
				consumed, more = at+2, true
			case len(data) > maxPartHead:
				s.state, more = formSkip, true
			}
		case formValue:
			at := bytes.Index(data, s.delimiter)
			switch {
			case at >= 2:
				if value := data[2:at]; len(value) <= maxFieldValue {
					s.found(string(value))
				}
				s.state = formDone
			case at >= 0 || len(data) > maxFieldValue+len(s.delimiter)+2:
				s.state = formDone
			}
		case formSkip:
			if at := bytes.Index(data, s.delimiter); at >= 0 {
				consumed, more, s.state = at+len(s.delimiter), true, formAfterDelimiter
			} else {
				consumed = max(len(data)-len(s.delimiter)+1, 0)
			}
		}
		data = data[consumed:]
		if !more {
			break
		}
	}
	if s.state == formDone {
		s.pending = nil
		return
	}
	// what is left is short: a delimiter or a head that the next piece completes
	s.pending = append(s.pending[:0], data...)
}

// names reports whether the head of a part is that of the field: its
// Content-Disposition has name="<field>", which filename="<field>" is not.
func (s *formScanner) names(head []byte) bool {
	for {
		at := bytes.Index(head, s.field)
		if at < 0 {
			return false
		}
		if at == 0 || head[at-1] == ' ' || head[at-1] == ';' || head[at-1] == '\t' {
			return true
		}
		head = head[at+1:]
	}
}
