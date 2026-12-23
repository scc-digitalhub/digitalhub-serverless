// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package rtsp

import (
	"bytes"
	"fmt"
	"sync"

	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/pion/rtp"
)

// maxGroupBytes bounds what one event of video_output h264 holds, 32 MiB.
// The frames that would take a group past it are left out until the next key
// frame. A variable for the tests.
var maxGroupBytes = 32 << 20

// startCode comes before every NAL unit of an Annex B stream.
var startCode = []byte{0, 0, 0, 1}

// bitstreamSource gives the function the H.264 video of an RTSP session
// without decoding it (video_output h264). It keeps the access units from the
// latest key frame on, as an Annex B stream with the parameter sets before
// the key frame, and gives them at every interval in which a frame arrived.
// Each event can be decoded on its own, and the last picture it decodes to
// is the latest frame of the stream.
//
// The NAL units are taken out of their RTP packets and written one after the
// other: no picture is decoded or encoded here.
type bitstreamSource struct {
	payloadType  uint8
	depacketizer interface {
		Decode(*rtp.Packet) ([][]byte, error)
	}

	mu sync.Mutex
	// the latest parameter sets, of the description or of the stream
	sps, pps []byte
	// the size the latest SPS gives, 0 when it could not be read
	width, height int
	// the group of pictures: from the latest key frame on, nil before the
	// first; only ever appended to, so that what an event was given stays
	// as it was
	group []byte
	// access units with a picture in group
	frames int
	// group could not take the latest frame: the frames wait for the next
	// key frame
	full bool
	// a frame was added since the last event
	fresh bool
}

func newBitstreamSource(video *format.H264) (*bitstreamSource, error) {
	depacketizer, err := video.CreateDecoder()
	if err != nil {
		return nil, fmt.Errorf("video format %s: %w", video.Codec(), err)
	}
	b := &bitstreamSource{payloadType: video.PayloadType(), depacketizer: depacketizer}
	sps, pps := video.SafeParams()
	if len(sps) > 0 {
		b.setSPS(sps)
	}
	if len(pps) > 0 {
		b.pps = bytes.Clone(pps)
	}
	return b, nil
}

// packet takes one RTP packet of the session.
func (b *bitstreamSource) packet(pkt *rtp.Packet, forma format.Format) {
	if forma.PayloadType() != b.payloadType {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	decoded, err := b.depacketizer.Decode(pkt)
	if err != nil || len(decoded) == 0 {
		return
	}
	accessUnit := make([][]byte, 0, len(decoded))
	var sps, pps, picture bool
	for _, unit := range decoded {
		if len(unit) == 0 {
			continue
		}
		accessUnit = append(accessUnit, unit)
		switch h264.NALUType(unit[0] & 0x1f) {
		case h264.NALUTypeSPS:
			b.setSPS(unit)
			sps = true
		case h264.NALUTypePPS:
			b.pps = bytes.Clone(unit)
			pps = true
		case h264.NALUTypeNonIDR, h264.NALUTypeDataPartitionA, h264.NALUTypeIDR:
			picture = true
		}
	}
	// what has no picture, such as parameter sets sent on their own, is
	// not a frame: the parameter sets are kept for the next key frame
	if !picture {
		return
	}

	if h264.IsRandomAccess(accessUnit) {
		// a new group, in a new buffer: an event keeps the one it was given
		group := make([]byte, 0, len(b.group))
		// a delimiter of the access unit stays the first of its units
		if h264.NALUType(accessUnit[0][0]&0x1f) == h264.NALUTypeAccessUnitDelimiter {
			group = appendUnit(group, accessUnit[0])
			accessUnit = accessUnit[1:]
		}
		if !sps && b.sps != nil {
			group = appendUnit(group, b.sps)
		}
		if !pps && b.pps != nil {
			group = appendUnit(group, b.pps)
		}
		b.group, b.frames, b.full = group, 0, false
	} else if b.group == nil || b.full {
		// joined between two key frames, or nothing more fits
		return
	}

	size := 0
	for _, unit := range accessUnit {
		size += len(startCode) + len(unit)
	}
	if len(b.group)+size > maxGroupBytes {
		b.full = true
		return
	}
	for _, unit := range accessUnit {
		b.group = appendUnit(b.group, unit)
	}
	b.frames++
	b.fresh = true
}

// setSPS keeps an SPS and the size it gives.
func (b *bitstreamSource) setSPS(unit []byte) {
	if bytes.Equal(unit, b.sps) {
		return
	}
	b.sps = bytes.Clone(unit)
	b.width, b.height = 0, 0
	var sps h264.SPS
	if err := sps.Unmarshal(unit); err == nil {
		b.width, b.height = sps.Width(), sps.Height()
	}
}

// appendUnit appends one NAL unit to an Annex B stream.
func appendUnit(stream, unit []byte) []byte {
	stream = append(stream, startCode...)
	return append(stream, unit...)
}

// emit returns the group when a frame was added to it.
func (b *bitstreamSource) emit() *item {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.fresh {
		return nil
	}
	b.fresh = false
	// the group is only appended to, and replaced at the next key frame:
	// what is given now is not written to again, and with its capacity
	// limited to its length, what the event is appended to does not reach
	// into the group either
	body := b.group[:len(b.group):len(b.group)]
	fields := map[string]any{"frames": b.frames}
	if b.width > 0 && b.height > 0 {
		fields["width"], fields["height"] = b.width, b.height
	}
	return &item{body: body, contentType: "video/h264", fields: fields}
}

func (b *bitstreamSource) close() {}
