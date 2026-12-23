// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package rtsp

import (
	"bytes"
	"fmt"
	"image/jpeg"
	"sync"

	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/pion/rtp"
)

// mjpegSource turns the Motion JPEG video of an RTSP session (RFC 2435) into
// frames: the packets of each frame are joined into a JPEG, and the function
// is given, at every interval, the latest one as it is. Nothing is decoded
// but the size in its header, so this needs no codec library, in any build.
type mjpegSource struct {
	payloadType  uint8
	depacketizer interface {
		Decode(*rtp.Packet) ([]byte, error)
	}

	mu sync.Mutex
	// the latest frame, nil once it was given
	frame []byte
}

func newMJPEGSource(video *format.MJPEG) (*mjpegSource, error) {
	depacketizer, err := video.CreateDecoder()
	if err != nil {
		return nil, fmt.Errorf("video format %s: %w", video.Codec(), err)
	}
	return &mjpegSource{payloadType: video.PayloadType(), depacketizer: depacketizer}, nil
}

// packet takes one RTP packet of the session.
func (m *mjpegSource) packet(pkt *rtp.Packet, forma format.Format) {
	if forma.PayloadType() != m.payloadType {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// a frame needs all its packets: until then, and for the end of a frame
	// joined in the middle, there is an error and no frame
	frame, err := m.depacketizer.Decode(pkt)
	if err != nil || len(frame) == 0 {
		return
	}
	// the depacketizer joins the fragments into a new buffer
	m.frame = frame
}

// emit returns the latest frame, once.
func (m *mjpegSource) emit() *item {
	m.mu.Lock()
	frame := m.frame
	m.frame = nil
	m.mu.Unlock()
	if frame == nil {
		return nil
	}
	header, err := jpeg.DecodeConfig(bytes.NewReader(frame))
	if err != nil {
		// a frame whose packets did not make a JPEG
		return nil
	}
	return &item{body: frame, contentType: "image/jpeg", fields: map[string]any{"width": header.Width, "height": header.Height}}
}

func (m *mjpegSource) close() {}
