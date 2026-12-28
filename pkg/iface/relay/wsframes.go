// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package relay

import (
	"encoding/binary"
	"io"
	"sync"

	"go.opentelemetry.io/otel/attribute"
)

// Opcodes of WebSocket frames (RFC 6455, section 5.2).
const (
	wsContinuation = 0x0
	wsText         = 0x1
	wsBinary       = 0x2
	wsClose        = 0x8
	wsPing         = 0x9
	wsPong         = 0xA
)

// wsFrames reads the frames of one direction of a WebSocket connection as
// its bytes pass. It changes nothing and keeps nothing: it reads the head
// of each frame, to know where the next one begins, and counts the messages
// and the bytes of their payloads. A message in several frames is one
// message. With an extension that compresses, the bytes are those on the
// wire.
//
// A stream that is not made of WebSocket frames is left alone from where it
// stops being one: what was counted until then stands.
type wsFrames struct {
	// onMessage is told each message when it is complete, with the size of
	// its payload. It may be nil.
	onMessage func(size int64)

	mu sync.Mutex
	// the head of the frame being read: two bytes, the extended length,
	// the masking key
	head [14]byte
	have int
	// left is what remains of the payload of the frame being passed
	left int64
	// of the frame being passed: its opcode, whether it ends its message
	opcode byte
	final  bool
	// of a close frame: the first two bytes of its payload, which are the
	// status, and the key they are masked with
	status     [2]byte
	statusHave int
	mask       [4]byte
	masked     bool
	// size of the message being passed, over its frames
	size int64

	messages  int64
	bytes     int64
	closeCode int // 0: no close frame seen, or one without a status
	closed    bool
	broken    bool
}

// wsHeadLength is how long the head of a frame is, given its first two bytes.
func wsHeadLength(first, second byte) int {
	length := 2
	switch second & 0x7f {
	case 126:
		length += 2
	case 127:
		length += 8
	}
	if second&0x80 != 0 {
		length += 4
	}
	return length
}

func (f *wsFrames) Write(p []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for len(p) > 0 && !f.broken {
		if f.left > 0 {
			passed := int(min(int64(len(p)), f.left))
			if f.opcode == wsClose && f.statusHave < 2 {
				f.statusHave += copy(f.status[f.statusHave:], p[:passed])
			}
			f.left -= int64(passed)
			p = p[passed:]
			if f.left == 0 {
				f.end()
			}
			continue
		}
		// the head of the next frame, which may come in pieces
		want := 2
		if f.have >= 2 {
			want = wsHeadLength(f.head[0], f.head[1])
		}
		taken := copy(f.head[f.have:want], p)
		f.have += taken
		p = p[taken:]
		if f.have < 2 || f.have < wsHeadLength(f.head[0], f.head[1]) {
			continue
		}
		f.begin()
	}
}

// begin reads the head of a frame, which is complete.
func (f *wsFrames) begin() {
	first, second := f.head[0], f.head[1]
	f.have = 0
	opcode := first & 0x0f
	var length uint64
	rest := f.head[2:]
	switch second & 0x7f {
	case 126:
		length = uint64(binary.BigEndian.Uint16(rest))
		rest = rest[2:]
	case 127:
		length = binary.BigEndian.Uint64(rest)
		rest = rest[8:]
	default:
		length = uint64(second & 0x7f)
	}
	f.masked = second&0x80 != 0
	if f.masked {
		copy(f.mask[:], rest[:4])
	}
	control := opcode >= wsClose
	switch {
	case opcode > wsBinary && opcode < wsClose, opcode > wsPong,
		length > 1<<62,
		control && (length > 125 || first&0x80 == 0),
		opcode == wsContinuation && f.final:
		// not a frame of the protocol: whatever these bytes are, they are
		// not read as one
		f.broken = true
		return
	}
	if !control {
		if opcode != wsContinuation {
			f.size = 0
		}
		f.final = first&0x80 != 0
		f.size += int64(length)
	}
	f.opcode = opcode
	f.statusHave = 0
	f.left = int64(length)
	if f.left == 0 {
		f.end()
	}
}

// end notes a frame whose payload has passed.
func (f *wsFrames) end() {
	switch f.opcode {
	case wsClose:
		f.closed = true
		if f.statusHave == 2 && f.closeCode == 0 {
			status := f.status
			if f.masked {
				status[0] ^= f.mask[0]
				status[1] ^= f.mask[1]
			}
			f.closeCode = int(binary.BigEndian.Uint16(status[:]))
		}
	case wsPing, wsPong:
	default:
		if !f.final {
			return // the message goes on in the next frame
		}
		f.messages++
		f.bytes += f.size
		if f.onMessage != nil {
			f.onMessage(f.size)
		}
		f.size = 0
	}
}

// newWSFrames returns a reader that expects the first frame of a message:
// between two messages a continuation has nothing to continue.
func newWSFrames(onMessage func(size int64)) *wsFrames {
	return &wsFrames{onMessage: onMessage, final: true}
}

func (f *wsFrames) totals() (messages, bytes int64, closeCode int, closed bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.messages, f.bytes, f.closeCode, f.closed
}

// wsSession is what is read of an upgraded WebSocket connection: its two
// directions.
type wsSession struct {
	received, sent *wsFrames
}

// Attributes are those of the span of the connection.
func (s *wsSession) Attributes() []attribute.KeyValue {
	received, receivedBytes, clientCode, clientClosed := s.received.totals()
	sent, sentBytes, workloadCode, workloadClosed := s.sent.totals()
	attributes := []attribute.KeyValue{
		attribute.Int64("dh.websocket.messages.received", received),
		attribute.Int64("dh.websocket.messages.sent", sent),
		attribute.Int64("dh.websocket.bytes.received", receivedBytes),
		attribute.Int64("dh.websocket.bytes.sent", sentBytes),
	}
	// How the connection ended: the status of the closing handshake, as the
	// client or the workload gave it, or neither when it was cut.
	switch {
	case clientCode != 0:
		attributes = append(attributes, attribute.Int("dh.websocket.close_code", clientCode))
	case workloadCode != 0:
		attributes = append(attributes, attribute.Int("dh.websocket.close_code", workloadCode))
	}
	attributes = append(attributes, attribute.Bool("dh.websocket.closed", clientClosed || workloadClosed))
	return attributes
}

func (s *wsSession) Write([]byte) {}

// observedConn is the connection to the workload after an upgrade, as the
// reverse proxy copies it to and from the client: what is read of it comes
// from the workload, and what is written to it comes from the client.
type observedConn struct {
	io.ReadWriteCloser
	session *wsSession
}

func (c *observedConn) Read(p []byte) (int, error) {
	n, err := c.ReadWriteCloser.Read(p)
	if n > 0 {
		c.session.sent.Write(p[:n])
	}
	return n, err
}

func (c *observedConn) Write(p []byte) (int, error) {
	n, err := c.ReadWriteCloser.Write(p)
	if n > 0 {
		c.session.received.Write(p[:n])
	}
	return n, err
}

// halfClosing is an observedConn whose connection can be closed for
// writing alone. The reverse proxy looks for the method: with it, a client
// that has sent all it had and goes on reading still gets what the workload
// answers; without it, the end of what the client sends closes both ways.
type halfClosing struct {
	*observedConn
	closeWrite func() error
}

func (c halfClosing) CloseWrite() error { return c.closeWrite() }

// observe returns the connection to the workload with its frames read as
// they pass, and with what the connection itself can do.
func observe(backend io.ReadWriteCloser, session *wsSession) io.ReadWriteCloser {
	observed := &observedConn{ReadWriteCloser: backend, session: session}
	if closer, can := backend.(interface{ CloseWrite() error }); can {
		return halfClosing{observedConn: observed, closeWrite: closer.CloseWrite}
	}
	return observed
}
