// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package rtsp is the sink that serves the answers of a function as an RTSP
// stream: JPEG frames as MJPEG video, or 16-bit PCM as audio.
package rtsp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"log/slog"
	"sync"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/format/rtplpcm"
	"github.com/bluenviron/gortsplib/v5/pkg/format/rtpmjpeg"
)

// Kind is the kind of the sink.
const Kind = "rtsp"

// videoClockRate is the clock of RTP video, in ticks per second.
const videoClockRate = 90000

// Configuration for RTSP sink
type Configuration struct {
	Port       int    `json:"port,omitempty"`
	Path       string `json:"path,omitempty"`
	Type       string `json:"type,omitempty"` // "video" or "audio"
	SampleRate int    `json:"sample_rate,omitempty"`
	Channels   int    `json:"channels,omitempty"`
	// RTPPort is the UDP port clients are sent RTP from, for those that ask
	// for the UDP transport; RTCP uses the next one. It must be even. Zero
	// serves over TCP only, inside the RTSP connection. Default 8000.
	RTPPort *int `json:"rtp_port,omitempty"`
}

// DefaultRTPPort is the UDP port of RTP when the configuration names none.
const DefaultRTPPort = 8000

// Sink implements RTSP streaming using gortsplib
type Sink struct {
	logger        *slog.Logger
	configuration *Configuration
	server        *gortsplib.Server
	stream        *gortsplib.ServerStream
	mjpegFormat   *format.MJPEG
	mjpegEncoder  *rtpmjpeg.Encoder
	lpcmFormat    *format.LPCM
	lpcmEncoder   *rtplpcm.Encoder
	// mutex lets one answer out at a time: the encoders number their packets
	mutex sync.Mutex
	// the RTP time of the stream: of the last video frame, on a clock that
	// started with the sink, and of the next audio sample
	started        time.Time
	frames         int
	videoTimestamp uint32
	audioTimestamp uint32

	stopOnce sync.Once
	wg       sync.WaitGroup
}

// New returns the sink that attributes describe. It is not started.
func New(attributes json.RawMessage, logger *slog.Logger) (*Sink, error) {
	config := &Configuration{
		Port:       8554,
		Path:       "/stream",
		Type:       "video",
		SampleRate: 16000,
		Channels:   1,
	}

	if err := json.Unmarshal(attributes, config); err != nil {
		return nil, fmt.Errorf("failed to parse rtsp sink configuration: %w", err)
	}

	if config.Type != "video" && config.Type != "audio" {
		return nil, fmt.Errorf("invalid rtsp type: %s (must be 'video' or 'audio')", config.Type)
	}

	if config.SampleRate < 1 || config.Channels < 1 {
		return nil, errors.New("rtsp sample_rate and channels must be positive")
	}

	if config.RTPPort == nil {
		port := DefaultRTPPort
		config.RTPPort = &port
	}
	if port := *config.RTPPort; port < 0 || port > 65534 || port%2 != 0 {
		return nil, fmt.Errorf("rtsp rtp_port must be an even port, or 0 for TCP only, got %d", port)
	}

	return &Sink{
		logger:        logger,
		configuration: config,
	}, nil
}

// Start starts the RTSP server
func (s *Sink) Start() error {
	s.logger.Info("Starting RTSP sink",
		"port", s.configuration.Port,
		"path", s.configuration.Path,
		"type", s.configuration.Type)

	// Create media description based on type
	var desc description.Session

	if s.configuration.Type == "video" {
		// MJPEG video format
		s.mjpegFormat = &format.MJPEG{}
		desc = description.Session{
			Title: "DigitalHub MJPEG Stream",
			Medias: []*description.Media{{
				Type:    description.MediaTypeVideo,
				Formats: []format.Format{s.mjpegFormat},
			}},
		}

		// Create MJPEG encoder
		var err error
		s.mjpegEncoder, err = s.mjpegFormat.CreateEncoder()
		if err != nil {
			return fmt.Errorf("failed to create MJPEG encoder: %w", err)
		}
	} else {
		// LPCM audio format: the function gives little-endian PCM, which
		// goes out in network byte order
		s.lpcmFormat = &format.LPCM{
			PayloadTyp:   96,
			BitDepth:     16,
			SampleRate:   s.configuration.SampleRate,
			ChannelCount: s.configuration.Channels,
		}
		desc = description.Session{
			Title: "DigitalHub PCM Stream",
			Medias: []*description.Media{{
				Type:    description.MediaTypeAudio,
				Formats: []format.Format{s.lpcmFormat},
			}},
		}

		// Create LPCM encoder
		var err error
		s.lpcmEncoder, err = s.lpcmFormat.CreateEncoder()
		if err != nil {
			return fmt.Errorf("failed to create LPCM encoder: %w", err)
		}
	}

	// Create RTSP server
	server := &gortsplib.Server{
		Handler: &rtspHandler{
			sink:   s,
			logger: s.logger,
		},
		RTSPAddress: fmt.Sprintf(":%d", s.configuration.Port),
	}
	ports := fmt.Sprintf("port %d", s.configuration.Port)
	if rtpPort := *s.configuration.RTPPort; rtpPort != 0 {
		// the UDP transport: RTP on one port, RTCP on the next
		server.UDPRTPAddress = fmt.Sprintf(":%d", rtpPort)
		server.UDPRTCPAddress = fmt.Sprintf(":%d", rtpPort+1)
		ports += fmt.Sprintf(", rtp_port %d and UDP port %d after it", rtpPort, rtpPort+1)
	}

	// Start the server first to initialize it
	if err := server.Start(); err != nil {
		// the ports are named: two sinks in one gateway need different ones
		return fmt.Errorf("failed to start RTSP server (%s): %w", ports, err)
	}

	// Now create the server stream after server is initialized
	stream := &gortsplib.ServerStream{
		Server: server,
		Desc:   &desc,
	}
	if err := stream.Initialize(); err != nil {
		server.Close()
		return fmt.Errorf("failed to start RTSP server: %w", err)
	}
	s.mutex.Lock()
	s.server = server
	s.stream = stream
	s.started = time.Now()
	s.mutex.Unlock()

	// Wait for server in a goroutine
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		server.Wait() // nolint: errcheck
	}()

	return nil
}

// Stop stops the RTSP sink
func (s *Sink) Stop(ctx context.Context) error {
	s.stopOnce.Do(func() {
		s.mutex.Lock()
		stream := s.stream
		s.stream = nil
		s.mutex.Unlock()

		if stream != nil {
			stream.Close()
		}

		if s.server != nil {
			s.server.Close()
		}
	})

	s.wg.Wait()

	return nil
}

// Write sends data to the RTSP stream
func (s *Sink) Write(ctx context.Context, data []byte, metadata map[string]any) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	if s.stream == nil {
		return fmt.Errorf("rtsp sink not started")
	}

	if s.configuration.Type == "video" {
		return s.writeVideoFrame(data)
	}
	return s.writeAudioFrame(data)
}

// ensureJPEGDimensionsValid ensures JPEG dimensions are multiples of 8
// by decoding, cropping if needed, and re-encoding
func ensureJPEGDimensionsValid(jpegData []byte) ([]byte, error) {
	// The dimensions are in the header: a frame that needs no cropping, which
	// is nearly every frame, is not decoded.
	header, err := jpeg.DecodeConfig(bytes.NewReader(jpegData))
	if err != nil {
		return nil, fmt.Errorf("failed to decode JPEG: %w", err)
	}
	width := header.Width
	height := header.Height

	// Check if dimensions are already valid
	if width%8 == 0 && height%8 == 0 {
		return jpegData, nil
	}

	img, err := jpeg.Decode(bytes.NewReader(jpegData))
	if err != nil {
		return nil, fmt.Errorf("failed to decode JPEG: %w", err)
	}

	// Crop to nearest multiple of 8 (round down)
	newWidth := (width / 8) * 8
	newHeight := (height / 8) * 8

	if newWidth == 0 || newHeight == 0 {
		return nil, fmt.Errorf("image too small to crop to valid dimensions (width=%d, height=%d)", width, height)
	}

	// Create cropped image
	croppedImg := img.(interface {
		SubImage(image.Rectangle) image.Image
	}).SubImage(image.Rect(0, 0, newWidth, newHeight))

	// Re-encode to JPEG
	var buf bytes.Buffer
	err = jpeg.Encode(&buf, croppedImg, &jpeg.Options{Quality: 90})
	if err != nil {
		return nil, fmt.Errorf("failed to re-encode JPEG: %w", err)
	}

	return buf.Bytes(), nil
}

// writeVideoFrame writes a MJPEG frame to the stream
func (s *Sink) writeVideoFrame(jpegData []byte) error {
	if s.stream == nil || s.mjpegEncoder == nil {
		return fmt.Errorf("stream not initialized")
	}

	// Ensure JPEG dimensions are valid (multiples of 8)
	validJPEG, err := ensureJPEGDimensionsValid(jpegData)
	if err != nil {
		return fmt.Errorf("failed to validate JPEG dimensions: %w", err)
	}

	// Encode JPEG to RTP packets
	packets, err := s.mjpegEncoder.Encode(validJPEG)
	if err != nil {
		return fmt.Errorf("failed to encode MJPEG: %w", err)
	}

	// The packets of a frame carry the time of the frame, on the 90 kHz clock
	// of RTP video: a client orders and paces the frames by it. The encoder
	// leaves it at zero.
	now := time.Now()
	timestamp := uint32(now.Sub(s.started) * videoClockRate / time.Second)
	if s.frames > 0 && int32(timestamp-s.videoTimestamp) <= 0 {
		// two frames within one tick of the clock
		timestamp = s.videoTimestamp + 1
	}
	s.videoTimestamp = timestamp
	s.frames++

	// Write all RTP packets to the stream
	media := s.stream.Desc.Medias[0]
	for _, pkt := range packets {
		pkt.Timestamp = timestamp
		err := s.stream.WritePacketRTPWithNTP(media, pkt, now)
		if err != nil {
			return fmt.Errorf("failed to write RTP packet: %w", err)
		}
	}

	return nil
}

// writeAudioFrame writes a PCM audio frame to the stream
func (s *Sink) writeAudioFrame(pcmData []byte) error {
	if s.stream == nil || s.lpcmEncoder == nil {
		return fmt.Errorf("stream not initialized")
	}

	bytesPerFrame := 2 * s.configuration.Channels
	if len(pcmData) < bytesPerFrame {
		// not one sample for each channel: nothing to send
		return nil
	}

	// A function works with little-endian samples, as it is given them; RTP
	// carries them in network byte order.
	samples := make([]byte, len(pcmData)/2*2)
	for index := 0; index+1 < len(samples); index += 2 {
		samples[index], samples[index+1] = pcmData[index+1], pcmData[index]
	}

	// Encode PCM to RTP packets
	packets, err := s.lpcmEncoder.Encode(samples)
	if err != nil {
		return fmt.Errorf("failed to encode LPCM: %w", err)
	}

	// The encoder counts the samples from the start of what it is given:
	// the count goes on from one answer to the next. Write all RTP packets
	// to the stream.
	media := s.stream.Desc.Medias[0]
	for _, pkt := range packets {
		pkt.Timestamp += s.audioTimestamp
		err := s.stream.WritePacketRTP(media, pkt)
		if err != nil {
			return fmt.Errorf("failed to write RTP packet: %w", err)
		}
	}
	s.audioTimestamp += uint32(len(samples) / bytesPerFrame)

	return nil
}

// Kind returns the sink type
func (s *Sink) Kind() string {
	return Kind
}

// current is the stream clients are given, nil once the sink stopped.
func (s *Sink) current() *gortsplib.ServerStream {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return s.stream
}

// rtspHandler implements gortsplib.ServerHandler
type rtspHandler struct {
	sink   *Sink
	logger *slog.Logger
}

func (h *rtspHandler) OnConnOpen(ctx *gortsplib.ServerHandlerOnConnOpenCtx) {
	h.logger.Info("RTSP client connected", "remote", ctx.Conn.NetConn().RemoteAddr().String())
}

func (h *rtspHandler) OnConnClose(ctx *gortsplib.ServerHandlerOnConnCloseCtx) {
	h.logger.Info("RTSP client disconnected", "reason", fmt.Sprint(ctx.Error))
}

func (h *rtspHandler) OnSessionOpen(ctx *gortsplib.ServerHandlerOnSessionOpenCtx) {
	h.logger.Debug("RTSP session opened")
}

func (h *rtspHandler) OnSessionClose(ctx *gortsplib.ServerHandlerOnSessionCloseCtx) {
	h.logger.Debug("RTSP session closed")
}

func (h *rtspHandler) OnDescribe(ctx *gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	h.logger.Debug("RTSP DESCRIBE request", "path", ctx.Path, "query", ctx.Query)

	// Return the stream if path matches
	if stream := h.sink.current(); stream != nil && ctx.Path == h.sink.configuration.Path {
		return &base.Response{
			StatusCode: base.StatusOK,
		}, stream, nil
	}

	return &base.Response{
		StatusCode: base.StatusNotFound,
	}, nil, nil
}

func (h *rtspHandler) OnSetup(ctx *gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	h.logger.Debug("RTSP SETUP request", "path", ctx.Path)

	// Validate path matches the configured stream path
	stream := h.sink.current()
	if stream == nil || ctx.Path != h.sink.configuration.Path {
		return &base.Response{
			StatusCode: base.StatusNotFound,
		}, nil, fmt.Errorf("path not found: %s", ctx.Path)
	}

	return &base.Response{
		StatusCode: base.StatusOK,
	}, stream, nil
}

func (h *rtspHandler) OnPlay(ctx *gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	h.logger.Debug("RTSP PLAY request")
	return &base.Response{
		StatusCode: base.StatusOK,
	}, nil
}

func (h *rtspHandler) OnRecord(ctx *gortsplib.ServerHandlerOnRecordCtx) (*base.Response, error) {
	return &base.Response{
		StatusCode: base.StatusNotImplemented,
	}, fmt.Errorf("recording not supported")
}

func (h *rtspHandler) OnAnnounce(ctx *gortsplib.ServerHandlerOnAnnounceCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return &base.Response{
		StatusCode: base.StatusNotImplemented,
	}, nil, fmt.Errorf("announce not supported")
}

func (h *rtspHandler) OnGetParameter(ctx *gortsplib.ServerHandlerOnGetParameterCtx) (*base.Response, error) {
	return &base.Response{
		StatusCode: base.StatusOK,
	}, nil
}

func (h *rtspHandler) OnSetParameter(ctx *gortsplib.ServerHandlerOnSetParameterCtx) (*base.Response, error) {
	return &base.Response{
		StatusCode: base.StatusOK,
	}, nil
}

func (h *rtspHandler) OnDecodeError(ctx *gortsplib.ServerHandlerOnDecodeErrorCtx) {
	h.logger.Warn("RTSP decode error", "error", fmt.Sprint(ctx.Error))
}
