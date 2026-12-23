// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package rtsp

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"sync"

	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/pion/rtp"
)

// jpegQuality is the quality of the frames given to the function.
const jpegQuality = 80

// newVideoSource picks the video of medias that the interface can give as it
// is configured to, and returns it with the media it is in: the session sets
// up that one only. With video_output jpeg, MJPEG comes before H.264, which
// needs a decoder.
func newVideoSource(configuration *Configuration, medias []*description.Media) (source, *description.Media, format.Format, error) {
	var mjpegMedia, h264Media *description.Media
	var mjpegFormat *format.MJPEG
	var h264Format *format.H264
	for _, medi := range medias {
		for _, forma := range medi.Formats {
			switch video := forma.(type) {
			case *format.MJPEG:
				if mjpegFormat == nil {
					mjpegMedia, mjpegFormat = medi, video
				}
			case *format.H264:
				if h264Format == nil {
					h264Media, h264Format = medi, video
				}
			}
		}
	}
	switch {
	case configuration.VideoOutput == VideoH264:
		if h264Format == nil {
			return nil, nil, nil, errors.New("the stream has no H.264 video, which is what video_output h264 gives")
		}
		reader, err := newBitstreamSource(h264Format)
		return reader, h264Media, h264Format, err
	case mjpegFormat != nil:
		reader, err := newMJPEGSource(mjpegFormat)
		return reader, mjpegMedia, mjpegFormat, err
	case h264Format != nil:
		if !H264Available {
			return nil, nil, nil, fmt.Errorf("the video of the stream is H.264: %w", ErrNoH264)
		}
		reader, err := newDecodedSource(h264Format)
		return reader, h264Media, h264Format, err
	}
	return nil, nil, nil, errors.New("the stream has no MJPEG or H.264 video, which are the video this interface reads")
}

// decodedSource turns the H.264 video of an RTSP session into frames: every
// frame of the stream is decoded, and the function is given, at every
// interval, the latest one as a JPEG.
type decodedSource struct {
	payloadType  uint8
	depacketizer interface {
		Decode(*rtp.Packet) ([][]byte, error)
	}

	mu sync.Mutex
	keyFrames
	// nil once closed: the packets of a session that is ending are dropped
	decoder *OpenH264Decoder
	// the decoder can start only at a key frame
	firstIDR bool
	// the latest decoded frame, in YUV 4:2:0, nil once it was given
	frame  []byte
	width  int
	height int
}

// newDecodedSource prepares the decoder of an H.264 format.
func newDecodedSource(video *format.H264) (*decodedSource, error) {
	depacketizer, err := video.CreateDecoder()
	if err != nil {
		return nil, fmt.Errorf("video format %s: %w", video.Codec(), err)
	}
	decoder, err := NewOpenH264Decoder()
	if err != nil {
		return nil, err
	}
	// the parameters of the description, for a stream that does not repeat
	// them before its key frames
	var parameters [][]byte
	sps, pps := video.SafeParams()
	if len(sps) > 0 {
		parameters = append(parameters, sps)
	}
	if len(pps) > 0 {
		parameters = append(parameters, pps)
	}
	if len(parameters) > 0 {
		decoder.Decode(parameters) // nolint: errcheck
	}
	return &decodedSource{payloadType: video.PayloadType(), depacketizer: depacketizer, decoder: decoder}, nil
}

// packet takes one RTP packet of the session.
func (v *decodedSource) packet(pkt *rtp.Packet, forma format.Format) {
	if forma.PayloadType() != v.payloadType {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.decoder == nil {
		return
	}
	accessUnit, err := v.depacketizer.Decode(pkt)
	if err != nil || accessUnit == nil {
		return
	}
	if !v.firstIDR {
		if !containsIDR(accessUnit) {
			v.missing("no key frame since the session began")
			return
		}
		v.firstIDR = true
		v.arrived()
	}
	yuv, width, height, err := v.decoder.Decode(accessUnit)
	if err != nil || yuv == nil {
		return
	}
	// the decoder returned a copy: it is kept as it is
	v.frame, v.width, v.height = yuv, width, height
}

// emit returns the latest frame as a JPEG, once.
func (v *decodedSource) emit() *item {
	v.mu.Lock()
	frame, width, height := v.frame, v.width, v.height
	v.frame = nil
	v.mu.Unlock()
	if frame == nil {
		return nil
	}
	encoded, err := EncodeFrameToJPEG(frame, width, height, jpegQuality)
	if err != nil {
		return nil
	}
	return &item{body: encoded, contentType: "image/jpeg", fields: map[string]any{"width": width, "height": height}}
}

func (v *decodedSource) close() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.decoder != nil {
		v.decoder.Close()
		v.decoder = nil
	}
}

// EncodeFrameToJPEG converts a YUV frame to JPEG format with the specified
// quality. The frame is planar 4:2:0: width × height bytes of luma, then two
// planes of chroma of (width+1)/2 × (height+1)/2 bytes each, which is how the
// decoder packs it and how the image package lays it out. With an odd width
// or height the planes of chroma are not a quarter of the luma.
func EncodeFrameToJPEG(yuv []byte, width, height int, quality int) ([]byte, error) {
	ySize := width * height
	uvSize := ((width + 1) / 2) * ((height + 1) / 2)
	if width <= 0 || height <= 0 || len(yuv) < ySize+2*uvSize {
		return nil, fmt.Errorf("a frame of %d bytes is not %d×%d YUV 4:2:0", len(yuv), width, height)
	}

	img := image.NewYCbCr(
		image.Rect(0, 0, width, height),
		image.YCbCrSubsampleRatio420,
	)

	copy(img.Y, yuv[:ySize])
	copy(img.Cb, yuv[ySize:ySize+uvSize])
	copy(img.Cr, yuv[ySize+uvSize:ySize+2*uvSize])

	var buf bytes.Buffer
	err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality})
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// containsIDR checks whether any of the supplied NALUs is an IDR frame
func containsIDR(nalus [][]byte) bool {
	for _, n := range nalus {
		if len(n) == 0 {
			continue
		}
		if (n[0] & 0x1F) == 5 {
			return true
		}
	}
	return false
}
