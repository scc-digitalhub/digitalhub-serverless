// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package rtsp

import (
	"fmt"
	"sync"

	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/pion/rtp"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/media"
)

// audioSource turns the audio of an RTSP session into windows of samples:
// the function is given, at every interval, the latest audio the window
// holds, as long as something new arrived.
type audioSource struct {
	window *media.Window
	fields map[string]any

	mu sync.Mutex
	// decoders turn the packets of a linear PCM format into samples, by
	// payload type; a format without one is given as it comes
	decoders map[uint8]*lpcm
}

type lpcm struct {
	decoder interface {
		Decode(*rtp.Packet) ([]byte, error)
	}
	bytesPerSample int
}

// newAudioSource prepares the audio formats of medias.
func newAudioSource(configuration *Configuration, medias []*description.Media) (*audioSource, error) {
	window, err := media.NewWindow(configuration.ChunkBytes, configuration.MaxBytes, configuration.TrimBytes)
	if err != nil {
		return nil, err
	}
	source := &audioSource{window: window, decoders: map[uint8]*lpcm{}, fields: map[string]any{}}
	for _, medi := range medias {
		for _, forma := range medi.Formats {
			pcm, ok := forma.(*format.LPCM)
			if !ok {
				continue
			}
			decoder, err := pcm.CreateDecoder()
			if err != nil {
				return nil, fmt.Errorf("audio format %s: %w", forma.Codec(), err)
			}
			source.decoders[forma.PayloadType()] = &lpcm{decoder: decoder, bytesPerSample: pcm.BitDepth / 8}
			source.fields["sample_rate"] = pcm.SampleRate
			source.fields["channels"] = pcm.ChannelCount
			source.fields["bit_depth"] = pcm.BitDepth
		}
	}
	return source, nil
}

// packet takes one RTP packet of the session.
func (a *audioSource) packet(pkt *rtp.Packet, forma format.Format) {
	a.mu.Lock()
	pcm := a.decoders[forma.PayloadType()]
	a.mu.Unlock()
	if pcm == nil {
		// not linear PCM: the payload as it is
		a.window.Push(pkt.Payload)
		return
	}
	samples, err := pcm.decoder.Decode(pkt)
	if err != nil || len(samples) == 0 {
		return
	}
	// RTP carries the samples in network byte order; what processes audio
	// expects them little-endian
	a.window.Push(littleEndian(samples, pcm.bytesPerSample))
}

// emit returns the window when it holds something new.
func (a *audioSource) emit() *item {
	body := a.window.Snapshot()
	if body == nil {
		return nil
	}
	return &item{body: body, contentType: "application/octet-stream", fields: a.fields}
}

func (a *audioSource) close() {}

// littleEndian returns big-endian samples of bytesPerSample bytes each with
// their bytes reversed. Samples of one byte are returned as they are.
func littleEndian(samples []byte, bytesPerSample int) []byte {
	if bytesPerSample < 2 {
		return samples
	}
	out := make([]byte, len(samples))
	for start := 0; start+bytesPerSample <= len(samples); start += bytesPerSample {
		for offset := range bytesPerSample {
			out[start+offset] = samples[start+bytesPerSample-1-offset]
		}
	}
	return out
}
