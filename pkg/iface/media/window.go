// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package media

import (
	"fmt"
	"sync"
)

// Defaults of a window, in bytes. With 16 kHz mono 16-bit audio a second is
// 32 000 bytes: the window holds up to 45 seconds and drops the oldest 35.
const (
	DefaultMaxBytes  = 1440000
	DefaultTrimBytes = 1120000
)

// Window is the rolling window of a byte stream, such as the samples of an
// audio stream. The stream is taken in chunks of a fixed size; the window
// holds the latest chunks, up to a maximum, and a snapshot of all of it is
// due whenever at least one new chunk arrived since the last one.
//
// It is the buffer of the stream mode of the websocket interface and of the
// audio of the rtsp interface, which have always worked the same way.
type Window struct {
	chunkBytes int
	maxBytes   int
	trimBytes  int

	mu       sync.Mutex
	partial  []byte // bytes that do not make a chunk yet
	buffer   []byte
	newBytes int
}

// NewWindow returns a window of chunks of chunkBytes. While it is over
// maxBytes its oldest trimBytes are dropped.
func NewWindow(chunkBytes, maxBytes, trimBytes int) (*Window, error) {
	switch {
	case chunkBytes < 1:
		return nil, fmt.Errorf("chunk_bytes must be positive, got %d", chunkBytes)
	case maxBytes < 1:
		return nil, fmt.Errorf("max_bytes must be positive, got %d", maxBytes)
	case trimBytes < 1 || trimBytes > maxBytes:
		// with nothing to trim the window would grow for ever
		return nil, fmt.Errorf("trim_bytes (%d) must be between 1 and max_bytes (%d)", trimBytes, maxBytes)
	}
	return &Window{chunkBytes: chunkBytes, maxBytes: maxBytes, trimBytes: trimBytes}, nil
}

// Push appends bytes of the stream. It does not keep data.
func (w *Window) Push(data []byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.partial = append(w.partial, data...)
	for len(w.partial) >= w.chunkBytes {
		w.buffer = append(w.buffer, w.partial[:w.chunkBytes]...)
		w.partial = w.partial[w.chunkBytes:]
		for len(w.buffer) > w.maxBytes {
			w.buffer = w.buffer[w.trimBytes:]
		}
		w.newBytes += w.chunkBytes
	}
	if len(w.partial) == 0 {
		// let go of the array the chunks were cut from
		w.partial = nil
	}
}

// Snapshot returns a copy of the window when at least one chunk arrived since
// the last snapshot, else nil.
func (w *Window) Snapshot() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.newBytes < w.chunkBytes {
		return nil
	}
	w.newBytes = 0
	return append([]byte(nil), w.buffer...)
}
