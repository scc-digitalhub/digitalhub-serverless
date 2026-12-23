// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package rtsp

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/bluenviron/gortsplib/v5/pkg/base"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/media"
)

// Defaults of the interface.
const (
	DefaultChunkBytes         = 16000
	DefaultMaxBytes           = media.DefaultMaxBytes
	DefaultTrimBytes          = media.DefaultTrimBytes
	DefaultProcessingInterval = 2000
	DefaultMediaType          = MediaAudio
	DefaultVideoOutput        = VideoJPEG
)

// Media types.
const (
	MediaAudio = "audio"
	MediaVideo = "video"
)

// What a video interface gives the function.
const (
	// VideoJPEG is the latest frame as a JPEG: the frames of an MJPEG
	// stream as they come, those of an H.264 stream decoded, which needs a
	// gateway built with the openh264 tag.
	VideoJPEG = "jpeg"
	// VideoH264 is the H.264 of the stream, not decoded: from the latest key
	// frame up to the latest frame.
	VideoH264 = "h264"
)

// Configuration holds the attributes of an rtsp interface, with the names of
// README.md.
type Configuration struct {
	// Name is the name of the interface in the configuration.
	Name string `json:"name"`
	// RTSPURL is the stream to read.
	RTSPURL string `json:"rtsp_url"`
	// ChunkBytes, MaxBytes and TrimBytes shape the window of audio the
	// function is given: see media.Window.
	ChunkBytes int `json:"chunk_bytes"`
	MaxBytes   int `json:"max_bytes"`
	TrimBytes  int `json:"trim_bytes"`
	// ProcessingInterval is how often the function is given what arrived,
	// in milliseconds.
	ProcessingInterval int `json:"processing_interval"`
	// MediaType is "audio" or "video".
	MediaType string `json:"media_type"`
	// VideoOutput is "jpeg" or "h264": what a video interface gives the
	// function.
	VideoOutput string `json:"video_output"`
	// Sink describes where the answers go: its kind and, next to it, the
	// attributes of that kind. Empty for none.
	Sink json.RawMessage `json:"sink"`
}

// NewConfiguration returns the configuration of an interface, which decode
// reads from the configuration file.
func NewConfiguration(decode func(target any) error) (*Configuration, error) {
	configuration := Configuration{
		ChunkBytes:         DefaultChunkBytes,
		MaxBytes:           DefaultMaxBytes,
		TrimBytes:          DefaultTrimBytes,
		ProcessingInterval: DefaultProcessingInterval,
		MediaType:          DefaultMediaType,
		VideoOutput:        DefaultVideoOutput,
	}
	if err := decode(&configuration); err != nil {
		return nil, fmt.Errorf("invalid rtsp interface: %w", err)
	}
	if configuration.RTSPURL == "" {
		return nil, errors.New("invalid rtsp interface: rtsp_url is required")
	}
	parsed, err := base.ParseURL(configuration.RTSPURL)
	if err != nil || (parsed.Scheme != "rtsp" && parsed.Scheme != "rtsps") || parsed.Host == "" {
		return nil, errors.New("invalid rtsp interface: rtsp_url must be an rtsp or rtsps URL")
	}
	switch configuration.MediaType {
	case MediaAudio:
		if _, err := media.NewWindow(configuration.ChunkBytes, configuration.MaxBytes, configuration.TrimBytes); err != nil {
			return nil, fmt.Errorf("invalid rtsp interface: %w", err)
		}
	case MediaVideo:
		if configuration.VideoOutput != VideoJPEG && configuration.VideoOutput != VideoH264 {
			return nil, fmt.Errorf("invalid rtsp interface: unsupported video_output %q: jpeg or h264", configuration.VideoOutput)
		}
	default:
		return nil, fmt.Errorf("invalid rtsp interface: unsupported media type %q", configuration.MediaType)
	}
	if configuration.ProcessingInterval < 1 {
		return nil, errors.New("invalid rtsp interface: processing_interval must be positive")
	}
	if configuration.Name == "" {
		configuration.Name = Kind
	}
	return &configuration, nil
}
