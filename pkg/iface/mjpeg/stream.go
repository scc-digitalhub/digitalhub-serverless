// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package mjpeg

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"strconv"
	"strings"
)

// defaultBoundary is assumed when the source does not name its boundary.
const defaultBoundary = "myboundary"

// maxHeaderLines bounds the headers of one part.
const maxHeaderLines = 64

// errFrameTooLarge is a frame that does not fit an event.
var errFrameTooLarge = errors.New("frame too large")

// extractBoundary returns the boundary parameter of a Content-Type such as
// "multipart/x-mixed-replace; boundary=frame", without the dashes some
// sources put in front of it, or "" when there is none.
func extractBoundary(contentType string) string {
	boundary := ""
	if _, parameters, err := mime.ParseMediaType(contentType); err == nil {
		boundary = parameters["boundary"]
	} else {
		// a header a strict parser refuses: take what follows "boundary="
		_, rest, found := strings.Cut(contentType, "boundary")
		if !found {
			return ""
		}
		_, value, found := strings.Cut(rest, "=")
		if !found {
			return ""
		}
		value, _, _ = strings.Cut(value, ";")
		boundary = strings.Trim(strings.TrimSpace(value), `"`)
	}
	return strings.TrimLeft(strings.TrimSpace(boundary), "-")
}

// frameReader reads the frames of a multipart/x-mixed-replace stream.
type frameReader struct {
	reader    *bufio.Reader
	delimiter []byte
	maxFrame  int
	// atHeaders is true when the delimiter of the next part was read already
	atHeaders bool
}

// newFrameReader reads frames delimited by boundary, of at most maxFrame
// bytes each.
func newFrameReader(body io.Reader, boundary string, maxFrame int) *frameReader {
	return &frameReader{
		reader:    bufio.NewReaderSize(body, 64<<10),
		delimiter: []byte("--" + boundary),
		maxFrame:  maxFrame,
	}
}

// next returns the next frame. A part with a Content-Length is read by its
// length; one without is read up to the next delimiter.
func (f *frameReader) next() ([]byte, error) {
	for {
		if !f.atHeaders {
			if _, err := f.readUntilDelimiter(0); err != nil {
				return nil, fmt.Errorf("reading the boundary: %w", err)
			}
		}
		f.atHeaders = false
		headers, err := f.readHeaders()
		if err != nil {
			return nil, fmt.Errorf("reading the headers of a frame: %w", err)
		}
		length, declared := contentLength(headers)
		if !declared {
			frame, err := f.readUntilDelimiter(f.maxFrame)
			if err != nil {
				return nil, fmt.Errorf("reading a frame: %w", err)
			}
			f.atHeaders = true
			if len(frame) == 0 {
				continue
			}
			return frame, nil
		}
		if length > f.maxFrame {
			return nil, fmt.Errorf("%w: %d bytes, the limit is %d", errFrameTooLarge, length, f.maxFrame)
		}
		if length == 0 {
			continue
		}
		frame := make([]byte, length)
		if _, err := io.ReadFull(f.reader, frame); err != nil {
			return nil, fmt.Errorf("reading a frame: %w", err)
		}
		return frame, nil
	}
}

// readUntilDelimiter reads up to and including the next line that holds the
// delimiter. With a limit above zero it returns what came before that line,
// without the line break that ends it, and fails when that is more than the
// limit; with a limit of zero it returns nothing. It never holds more than
// the limit, however long the stream goes on without a line break.
func (f *frameReader) readUntilDelimiter(limit int) ([]byte, error) {
	var content []byte
	lineStart := true
	for {
		piece, err := f.reader.ReadSlice('\n')
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
		// a piece is a whole line, or the part of a long one that fits the
		// buffer of the reader
		endsLine := err == nil
		if lineStart && (bytes.HasPrefix(bytes.TrimLeft(piece, "\r"), f.delimiter) || (limit == 0 && bytes.Contains(piece, f.delimiter))) {
			for !endsLine {
				_, err := f.reader.ReadSlice('\n')
				if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
					return nil, err
				}
				endsLine = err == nil
			}
			content = bytes.TrimSuffix(content, []byte("\n"))
			content = bytes.TrimSuffix(content, []byte("\r"))
			return content, nil
		}
		if limit > 0 {
			if len(content)+len(piece) > limit {
				return nil, fmt.Errorf("%w: more than %d bytes without a boundary", errFrameTooLarge, limit)
			}
			content = append(content, piece...)
		}
		lineStart = endsLine
	}
}

// readHeaders reads the headers of a part, up to the empty line that ends
// them. Names are in lower case.
func (f *frameReader) readHeaders() (map[string]string, error) {
	headers := make(map[string]string)
	for lines := 0; ; lines++ {
		line, err := f.reader.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			return nil, errors.New("a header without end: not an MJPEG stream")
		}
		if err != nil {
			return nil, err
		}

		// Empty line marks end of headers
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			return headers, nil
		}
		if lines >= maxHeaderLines {
			return nil, errors.New("too many headers: not an MJPEG stream")
		}

		// Parse header
		name, value, found := bytes.Cut(trimmed, []byte(":"))
		if found {
			headers[strings.ToLower(string(bytes.TrimSpace(name)))] = string(bytes.TrimSpace(value))
		}
	}
}

// contentLength returns the length a part declares; declared is false when
// it declares none that is a number.
func contentLength(headers map[string]string) (length int, declared bool) {
	value, ok := headers["content-length"]
	if !ok {
		return 0, false
	}
	length, err := strconv.Atoi(value)
	if err != nil || length < 0 {
		return 0, false
	}
	return length, true
}
