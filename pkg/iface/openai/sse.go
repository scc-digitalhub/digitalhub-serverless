// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package openai

import "bytes"

// maxEventLine is the longest line of a stream that is kept whole. A longer
// one is not held: what there is of it is passed on as it comes.
const maxEventLine = 256 << 10

var dataField = []byte("data:")

// sseScanner reads a stream of server-sent events as it passes and gives the
// content of each "data:" line. Lines that come whole in a piece are read in
// place; only a line cut by the end of a piece is copied.
//
// A data line longer than maxEventLine, such as the last event of a response
// that carries the whole of it, is given in pieces to long, when there is
// one: first is true for the piece that begins the content, and last for the
// call that ends it, whose piece may be empty.
type sseScanner struct {
	data func(data []byte)
	long func(piece []byte, first, last bool)
	// split is set when an event had more than one data line. The lines are
	// given one by one, which is not what such an event means; engines of
	// the OpenAI APIs do not send them.
	split bool

	partial []byte
	// the line being read is too long to keep: it is passed on when it is
	// data, and skipped otherwise
	overlong, passing bool
	inEvent           bool // a data line was seen since the last blank line
}

func (s *sseScanner) Write(p []byte) {
	for len(p) > 0 {
		end := bytes.IndexByte(p, '\n')
		if end < 0 {
			s.more(p)
			return
		}
		line := p[:end]
		p = p[end+1:]
		switch {
		case s.overlong:
			if s.passing {
				s.long(bytes.TrimSuffix(line, []byte("\r")), false, true)
			}
			s.overlong, s.passing = false, false
			continue
		case len(s.partial) > 0:
			if len(s.partial)+len(line) > maxEventLine {
				// what the line is shows in its first bytes, wherever the
				// piece before this one was cut
				if missing := len(dataField) + 1 - len(s.partial); missing > 0 {
					s.partial = append(s.partial, line[:missing]...)
					line = line[missing:]
				}
				s.begin(s.partial)
				s.more(line)
				if s.passing {
					s.long(nil, false, true)
				}
				s.overlong, s.passing = false, false
				s.partial = s.partial[:0]
				continue
			}
			s.partial = append(s.partial, line...)
			line = s.partial
		case len(line) > maxEventLine:
			// the same line is treated the same however it is cut
			s.begin(line)
			if s.passing {
				s.long(nil, false, true)
			}
			s.overlong, s.passing = false, false
			continue
		}
		s.line(line)
		s.partial = s.partial[:0]
	}
}

// more takes a piece of a line that has not ended.
func (s *sseScanner) more(p []byte) {
	switch {
	case s.overlong:
		if s.passing {
			s.long(p, false, false)
		}
	case len(s.partial)+len(p) > maxEventLine:
		s.begin(append(s.partial, p...))
		s.partial = s.partial[:0]
	default:
		s.partial = append(s.partial, p...)
	}
}

// begin starts a line that is too long to keep, with what there is of it.
func (s *sseScanner) begin(start []byte) {
	s.overlong = true
	content, isData := bytes.CutPrefix(start, dataField)
	s.passing = isData && s.long != nil
	if isData {
		s.event()
	}
	if s.passing {
		s.long(bytes.TrimPrefix(content, []byte(" ")), true, false)
	}
}

// event notes a data line, and whether its event had one already.
func (s *sseScanner) event() {
	if s.inEvent {
		s.split = true
	}
	s.inEvent = true
}

func (s *sseScanner) line(line []byte) {
	line = bytes.TrimSuffix(line, []byte("\r"))
	if len(line) == 0 {
		s.inEvent = false // the end of an event
		return
	}
	content, found := bytes.CutPrefix(line, dataField)
	if !found {
		return // an event name, an id, a comment
	}
	s.event()
	s.data(bytes.TrimPrefix(content, []byte(" ")))
}
