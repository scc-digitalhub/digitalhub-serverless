// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package openai

import "bytes"

// maxEventLine is the longest line of a stream that is looked at. A longer
// one is skipped: a line is kept only while it is cut between two pieces.
const maxEventLine = 256 << 10

// sseScanner reads a stream of server-sent events as it passes and gives the
// content of each "data:" line. Lines that come whole in a piece are read in
// place; only a line cut by the end of a piece is copied.
type sseScanner struct {
	data    func(data []byte)
	partial []byte
	skip    bool // the line being read is too long
}

func (s *sseScanner) Write(p []byte) {
	for len(p) > 0 {
		end := bytes.IndexByte(p, '\n')
		if end < 0 {
			if s.skip || len(s.partial)+len(p) > maxEventLine {
				s.skip, s.partial = true, s.partial[:0]
				return
			}
			s.partial = append(s.partial, p...)
			return
		}
		line := p[:end]
		p = p[end+1:]
		switch {
		case s.skip:
			s.skip = false
			continue
		case len(s.partial) > 0:
			if len(s.partial)+len(line) > maxEventLine {
				s.partial = s.partial[:0]
				continue
			}
			s.partial = append(s.partial, line...)
			line = s.partial
		case len(line) > maxEventLine:
			// the same line is skipped however it is cut
			continue
		}
		s.line(line)
		s.partial = s.partial[:0]
	}
}

func (s *sseScanner) line(line []byte) {
	line = bytes.TrimSuffix(line, []byte("\r"))
	content, found := bytes.CutPrefix(line, []byte("data:"))
	if !found {
		return // an event name, an id, a comment, the end of an event
	}
	s.data(bytes.TrimPrefix(content, []byte(" ")))
}
