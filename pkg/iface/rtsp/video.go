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

// videoSource turns the H.264 video of an RTSP session into frames: every
// frame of the stream is decoded, and the function is given, at every
// interval, the latest one as a JPEG.
type videoSource struct {
	fields map[string]any

	mu       sync.Mutex
	decoders map[uint8]*h264
	// the latest decoded frame, in YUV 4:2:0, nil once it was given
	frame  []byte
	width  int
	height int
}

// h264 is what one H.264 format of the session needs.
type h264 struct {
	depacketizer interface {
		Decode(*rtp.Packet) ([][]byte, error)
	}
	decoder *OpenH264Decoder
	// the decoder can start only at a key frame
	firstIDR bool
}

// newVideoSource prepares the H.264 formats of medias.
func newVideoSource(medias []*description.Media) (*videoSource, error) {
	source := &videoSource{decoders: map[uint8]*h264{}, fields: map[string]any{}}
	for _, medi := range medias {
		for _, forma := range medi.Formats {
			video, ok := forma.(*format.H264)
			if !ok {
				continue
			}
			depacketizer, err := video.CreateDecoder()
			if err != nil {
				source.close()
				return nil, fmt.Errorf("video format %s: %w", forma.Codec(), err)
			}
			decoder, err := NewOpenH264Decoder()
			if err != nil {
				source.close()
				return nil, err
			}
			source.decoders[forma.PayloadType()] = &h264{depacketizer: depacketizer, decoder: decoder}

			// feed SPS/PPS to decoder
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
		}
	}
	if len(source.decoders) == 0 {
		return nil, errors.New("the stream has no H.264 video, which is the only video this interface reads")
	}
	return source, nil
}

// packet takes one RTP packet of the session.
func (v *videoSource) packet(pkt *rtp.Packet, forma format.Format) {
	v.mu.Lock()
	defer v.mu.Unlock()
	video := v.decoders[forma.PayloadType()]
	if video == nil {
		return
	}
	accessUnit, err := video.depacketizer.Decode(pkt)
	if err != nil || accessUnit == nil {
		return
	}
	// wait first IDR
	if !video.firstIDR {
		if !containsIDR(accessUnit) {
			return
		}
		video.firstIDR = true
	}
	yuv, width, height, err := video.decoder.Decode(accessUnit)
	if err != nil || yuv == nil {
		return
	}
	// the decoder returned a copy: it is kept as it is
	v.frame, v.width, v.height = yuv, width, height
}

// emit returns the latest frame as a JPEG, once.
func (v *videoSource) emit() *item {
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
	fields := map[string]any{"width": width, "height": height}
	for name, value := range v.fields {
		fields[name] = value
	}
	return &item{body: encoded, contentType: "image/jpeg", fields: fields}
}

func (v *videoSource) close() {
	v.mu.Lock()
	defer v.mu.Unlock()
	for payloadType, video := range v.decoders {
		video.decoder.Close()
		delete(v.decoders, payloadType)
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
