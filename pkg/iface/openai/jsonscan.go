// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package openai

import (
	"bytes"
	"strings"
)

// maxCapture bounds the value kept of a key the gateway reads: a model
// name, a usage object. A longer value is not what was expected and is left.
const maxCapture = 4 << 10

// trackedDepth is how deep the scanner knows where it is. The values it
// looks for are at most three levels down; below that it only counts.
const trackedDepth = 4

// maxKey is the longest key the scanner compares.
const maxKey = 32

// jsonScanner reads a JSON document as it passes, in pieces of any size, and
// gives the raw value of the few keys it was asked for. It follows nesting
// and strings and decodes nothing else: a value it is not asked for is
// skipped, however large, and nothing of it is kept. A path names a key by
// the keys above it, with "[]" for an array: "model", "usage",
// "choices.[].finish_reason".
//
// It does not check that the document is valid: what is not JSON gives no
// values, or wrong ones that fail to decode, and never an error.
type jsonScanner struct {
	want map[string]bool
	// top holds the first key of every path asked for: under any other key
	// of the document nothing is looked for, and nothing is computed
	top  map[string]bool
	emit func(path string, raw []byte)

	stack [trackedDepth]frame
	depth int // containers open, tracked or not
	done  bool

	inString bool
	isKey    bool // the string being read is a key
	carry    int  // backslashes just before the next byte, modulo 2
	key      []byte
	longKey  bool
	scalar   bool // inside a number, true, false or null

	capturing bool
	capDepth  int // depth at which the captured value began
	capPath   string
	capture   []byte
	overflow  bool
}

type frame struct {
	object    bool
	key       string
	expectKey bool
}

func newJSONScanner(emit func(path string, raw []byte), paths ...string) *jsonScanner {
	want, top := make(map[string]bool, len(paths)), make(map[string]bool, len(paths))
	for _, path := range paths {
		want[path] = true
		first, _, _ := strings.Cut(path, ".")
		top[first] = true
	}
	return &jsonScanner{want: want, top: top, emit: emit}
}

// Write reads the next piece of the document.
func (s *jsonScanner) Write(p []byte) {
	for len(p) > 0 && !s.done {
		if s.inString {
			n, closed := s.skipString(p)
			s.keep(p[:n])
			p = p[n:]
			if closed {
				s.endString()
			}
			continue
		}
		c := p[0]
		switch c {
		case '"':
			s.endScalar()
			s.inString, s.carry = true, 0
			s.isKey = s.depth > 0 && s.depth <= trackedDepth && s.stack[s.depth-1].object && s.stack[s.depth-1].expectKey
			if s.isKey {
				s.key, s.longKey = s.key[:0], false
			} else {
				s.beginValue()
			}
			s.keepByte(c)
		case '{', '[':
			s.endScalar()
			s.beginValue()
			s.keepByte(c)
			if s.depth < trackedDepth {
				s.stack[s.depth] = frame{object: c == '{', expectKey: c == '{'}
			}
			s.depth++
		case '}', ']':
			s.endScalar()
			if s.depth == 0 {
				s.done = true // not a document
				break
			}
			s.depth--
			s.keepByte(c)
			if s.capturing && s.depth == s.capDepth {
				s.endCapture()
			}
			if s.depth == 0 {
				s.done = true
			}
		case ',':
			s.endScalar()
			s.keepByte(c)
			if s.depth > 0 && s.depth <= trackedDepth && s.stack[s.depth-1].object {
				s.stack[s.depth-1].expectKey = true
			}
		case ':':
			s.keepByte(c)
		case ' ', '\t', '\n', '\r':
			s.endScalar()
			s.keepByte(c)
		default:
			if !s.scalar {
				s.scalar = true
				s.beginValue()
			}
			s.keepByte(c)
		}
		p = p[1:]
	}
}

// skipString returns how many bytes of p belong to the string being read
// and whether its closing quote is among them. A string is most of what a
// large request is made of, an image in base64 for one, so it is searched
// for its end and not read byte by byte.
func (s *jsonScanner) skipString(p []byte) (n int, closed bool) {
	from := 0
	for {
		at := bytes.IndexByte(p[from:], '"')
		if at < 0 {
			// the backslashes at the end may escape the first byte of the
			// next piece
			trailing := 0
			for trailing < len(p) && p[len(p)-1-trailing] == '\\' {
				trailing++
			}
			if trailing == len(p) {
				trailing += s.carry
			}
			s.carry = trailing % 2
			return len(p), false
		}
		quote := from + at
		// a quote is escaped by an odd number of backslashes before it
		before := 0
		for before < quote && p[quote-1-before] == '\\' {
			before++
		}
		if before == quote {
			before += s.carry
		}
		if before%2 == 0 {
			s.carry = 0
			return quote + 1, true
		}
		from = quote + 1
	}
}

// keep adds bytes of a string to what is being kept of it.
func (s *jsonScanner) keep(p []byte) {
	if s.isKey {
		if len(s.key)+len(p) > maxKey+1 {
			s.longKey = true
		} else {
			s.key = append(s.key, p...)
		}
	}
	// a key inside a value that is kept is part of that value
	if s.capturing {
		if len(s.capture)+len(p) > maxCapture {
			s.overflow = true
			return
		}
		s.capture = append(s.capture, p...)
	}
}

func (s *jsonScanner) keepByte(c byte) {
	if !s.capturing {
		return
	}
	if len(s.capture) >= maxCapture {
		s.overflow = true
		return
	}
	s.capture = append(s.capture, c)
}

func (s *jsonScanner) endString() {
	s.inString = false
	if s.isKey {
		s.isKey = false
		top := &s.stack[s.depth-1]
		top.expectKey = false
		top.key = ""
		if !s.longKey && len(s.key) > 0 {
			top.key = string(s.key[:len(s.key)-1]) // without the closing quote
		}
		return
	}
	if s.capturing && s.depth == s.capDepth {
		s.endCapture()
	}
}

// endScalar ends a number or a literal, which has no closing mark of its own.
func (s *jsonScanner) endScalar() {
	if !s.scalar {
		return
	}
	s.scalar = false
	if s.capturing && s.depth == s.capDepth {
		s.endCapture()
	}
}

// beginValue starts keeping the value that begins here, if it is asked for.
func (s *jsonScanner) beginValue() {
	if s.capturing || s.depth == 0 || s.depth > trackedDepth {
		return
	}
	// the many values of a part of the document that is not looked at, the
	// numbers of an embedding for one, cost nothing more than this
	if !s.stack[0].object || !s.top[s.stack[0].key] {
		return
	}
	path := s.path()
	if !s.want[path] {
		return
	}
	s.capturing, s.capDepth, s.capPath = true, s.depth, path
	s.capture, s.overflow = s.capture[:0], false
}

func (s *jsonScanner) endCapture() {
	s.capturing = false
	if !s.overflow {
		s.emit(s.capPath, s.capture)
	}
}

// path names the value that begins at the current position.
func (s *jsonScanner) path() string {
	if s.depth == 1 && s.stack[0].object {
		return s.stack[0].key
	}
	var path strings.Builder
	for level := range s.depth {
		if level > 0 {
			path.WriteByte('.')
		}
		if s.stack[level].object {
			path.WriteString(s.stack[level].key)
		} else {
			path.WriteString("[]")
		}
	}
	return path.String()
}
