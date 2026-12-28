// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package worker drives workloads that speak the worker protocol
// (docs/spec/worker-protocol.md): a pool of processes started by the gateway,
// each on its own connection.
package worker

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
)

// ProtocolVersion is the version of the worker protocol.
const ProtocolVersion = 1

// Limits of a frame.
const (
	MaxHeaderSize       = 1 << 20
	DefaultMaxFrameSize = 64 << 20
)

// Frame types.
const (
	frameHello    = "hello"
	frameEvent    = "event"
	frameCancel   = "cancel"
	frameDrain    = "drain"
	frameStop     = "stop"
	frameStatus   = "status"
	frameReady    = "ready"
	frameResponse = "response"
	frameChunk    = "chunk"
	frameEnd      = "end"
	frameError    = "error"
	frameFatal    = "fatal"
)

// ErrFrame is a frame that breaks the protocol: the connection is unusable.
var ErrFrame = errors.New("worker protocol: invalid frame")

// outFrame is the header of the frames the gateway sends. A field left at its
// zero value is omitted, except those of an event, which eventFrame sets.
type outFrame struct {
	T        string `json:"t"`
	V        int    `json:"v,omitempty"`
	WorkerID *int   `json:"worker_id,omitempty"`
	MaxFrame int    `json:"max_frame,omitempty"`
	// Link names the connection, in the hello of a worker that a preloader
	// forks: the preloader gives the name back when it speaks of the worker
	Link       string `json:"link,omitempty"`
	ID         string `json:"id,omitempty"`
	DeadlineMs *int64 `json:"deadline_ms,omitempty"`
}

// eventFrame is the header of an event frame.
type eventFrame struct {
	T           string            `json:"t"`
	ID          string            `json:"id"`
	Kind        string            `json:"kind"`
	Name        string            `json:"name"`
	Method      string            `json:"method"`
	Path        string            `json:"path"`
	URL         string            `json:"url"`
	Headers     map[string]string `json:"headers"`
	Fields      map[string]any    `json:"fields"`
	ContentType string            `json:"content_type"`
	TS          int64             `json:"ts"`
	Traceparent string            `json:"traceparent,omitempty"`
	HasBody     bool              `json:"has_body"`
}

// inFrame is the header of the frames a worker sends: the union of their
// members. Unknown members are ignored.
type inFrame struct {
	T           string            `json:"t"`
	ID          string            `json:"id"`
	V           int               `json:"v"`
	PID         int               `json:"pid"`
	Concurrency int               `json:"concurrency"`
	Stage       string            `json:"stage"`
	Status      int               `json:"status"`
	ContentType string            `json:"content_type"`
	Headers     map[string]string `json:"headers"`
	Message     string            `json:"message"`
	Traceback   string            `json:"traceback"`
}

// frameBuffers returns a frame as what is written to a connection: the
// prefix with the header, and the body, which is not copied.
func frameBuffers(header any, body []byte) (net.Buffers, error) {
	encoded, err := json.Marshal(header)
	if err != nil {
		return nil, err
	}
	if len(encoded) > MaxHeaderSize {
		return nil, fmt.Errorf("%w: header of %d bytes", ErrFrame, len(encoded))
	}
	prefix := make([]byte, 8, 8+len(encoded))
	binary.BigEndian.PutUint32(prefix[0:4], uint32(len(encoded)))
	binary.BigEndian.PutUint32(prefix[4:8], uint32(len(body)))
	buffers := net.Buffers{append(prefix, encoded...)}
	if len(body) > 0 {
		buffers = append(buffers, body)
	}
	return buffers, nil
}

// writeFrame writes one frame. The prefix, the header and the body go out in
// one call, which is one system call on a socket, without copying the body.
// It returns how many bytes of the frame were written.
func writeFrame(w io.Writer, header any, body []byte) (int64, error) {
	buffers, err := frameBuffers(header, body)
	if err != nil {
		return 0, err
	}
	return buffers.WriteTo(w)
}

// readFrame reads one frame and returns its raw header and its body.
func readFrame(r io.Reader, maxFrameSize int) (header, body []byte, err error) {
	var prefix [8]byte
	if _, err := io.ReadFull(r, prefix[:]); err != nil {
		return nil, nil, err
	}
	headerLength := int(binary.BigEndian.Uint32(prefix[0:4]))
	bodyLength := int(binary.BigEndian.Uint32(prefix[4:8]))
	if headerLength == 0 || headerLength > MaxHeaderSize {
		return nil, nil, fmt.Errorf("%w: header length %d", ErrFrame, headerLength)
	}
	if headerLength+bodyLength > maxFrameSize {
		return nil, nil, fmt.Errorf("%w: %d bytes exceed the limit of %d", ErrFrame, headerLength+bodyLength, maxFrameSize)
	}
	header = make([]byte, headerLength)
	if _, err := io.ReadFull(r, header); err != nil {
		return nil, nil, unexpectedEOF(err)
	}
	if bodyLength > 0 {
		body = make([]byte, bodyLength)
		if _, err := io.ReadFull(r, body); err != nil {
			return nil, nil, unexpectedEOF(err)
		}
	}
	return header, body, nil
}

func unexpectedEOF(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

// decodeHeader parses the header of a frame sent by a worker.
func decodeHeader(raw []byte) (*inFrame, error) {
	frame := &inFrame{}
	if err := json.Unmarshal(raw, frame); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrFrame, err)
	}
	if frame.T == "" {
		return nil, fmt.Errorf("%w: no type", ErrFrame)
	}
	return frame, nil
}
