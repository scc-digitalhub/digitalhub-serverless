// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package rtsp implements the rtsp interface: the gateway reads an RTSP
// stream, as a client of the camera or of the media server, and gives the
// workload what arrived at a fixed interval: the latest window of audio, or
// the video. What the workload answers goes to the sink of the interface, if
// it has one.
//
// Video is given as the latest frame as a JPEG (video_output jpeg) or as the
// H.264 of the stream, not decoded (video_output h264). A JPEG is an MJPEG
// frame as it came, which works in any build, or an H.264 frame decoded with
// OpenH264, which needs a gateway built with cgo and the openh264 tag.
package rtsp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/pion/rtp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/media"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
)

// Kind is the kind of the interface.
const Kind = "rtsp"

// DefaultReconnectInterval is how long the interface waits before it connects
// again to a stream that ended or could not be reached.
const DefaultReconnectInterval = 5 * time.Second

// DefaultUnsupportedInterval is how long it waits before it looks again at a
// stream this gateway cannot give as configured: trying again does not help
// until the camera or the configuration changes.
const DefaultUnsupportedInterval = time.Minute

// Options configure the interface.
type Options struct {
	Configuration *Configuration
	Pipeline      pipeline.Pipeline
	// Lanes is how many items are with the workload at the same time.
	// Default 1.
	Lanes int
	// ReconnectInterval defaults to DefaultReconnectInterval.
	ReconnectInterval time.Duration
	// UnsupportedInterval defaults to DefaultUnsupportedInterval.
	UnsupportedInterval time.Duration
	Logger              *slog.Logger
	// MeterProvider defaults to the global one.
	MeterProvider metric.MeterProvider
}

// item is what a source has for the function at one interval.
type item struct {
	body        []byte
	contentType string
	fields      map[string]any
}

// source turns the packets of one RTSP session into items.
type source interface {
	// packet takes one RTP packet. It is called from the reader of the
	// session.
	packet(pkt *rtp.Packet, forma format.Format)
	// emit returns what there is for the function since the last call, or
	// nil.
	emit() *item
	close()
}

// Server is a running rtsp interface.
type Server struct {
	opts   Options
	stream string // the URL without its password
	buffer *media.Buffer
	output *media.Output

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	client  *gortsplib.Client
	current source // of the session that is open, nil without one
}

// New returns an interface that is not reading yet.
func New(opts Options) (*Server, error) {
	if opts.Configuration == nil || opts.Pipeline == nil {
		return nil, errors.New("rtsp interface: a configuration and a pipeline are required")
	}
	configuration := opts.Configuration
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.ReconnectInterval <= 0 {
		opts.ReconnectInterval = DefaultReconnectInterval
	}
	if opts.UnsupportedInterval <= 0 {
		opts.UnsupportedInterval = DefaultUnsupportedInterval
	}
	opts.Logger = opts.Logger.With("interface", Kind, "name", configuration.Name)
	s := &Server{opts: opts, stream: media.RedactURL(configuration.RTSPURL)}

	var err error
	if s.output, err = media.NewOutput(configuration.Sink, opts.Logger); err != nil {
		return nil, fmt.Errorf("rtsp interface %q: %w", configuration.Name, err)
	}
	operation := "window"
	if configuration.MediaType == MediaVideo {
		operation = "frame"
		if configuration.VideoOutput == VideoH264 {
			operation = "segment"
		}
	}
	if s.buffer, err = media.NewBuffer(media.Options{
		Interface: Kind, Name: configuration.Name, Operation: operation,
		Attributes: []attribute.KeyValue{attribute.String("url.full", s.stream), attribute.String("dh.media.type", configuration.MediaType)},
		Pipeline:   opts.Pipeline, Lanes: opts.Lanes, Deliver: s.output.Deliver,
		Logger: opts.Logger, MeterProvider: opts.MeterProvider,
	}); err != nil {
		return nil, err
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	return s, nil
}

// ErrNoH264 is the error of a session whose H.264 video would be given as
// JPEG frames by a gateway that cannot decode it.
var ErrNoH264 = errors.New("giving H.264 as JPEG frames needs a gateway built with cgo and the openh264 tag, and this one was built without it: " +
	"set video_output to h264 to be given the video undecoded, or see docs/openh264.md")

// Start starts the sink and reads the stream in the background. A stream
// that cannot be reached does not fail the start: it is tried again.
func (s *Server) Start() error {
	if err := s.output.Start(); err != nil {
		return fmt.Errorf("rtsp interface %q: starting the sink: %w", s.opts.Configuration.Name, err)
	}
	s.buffer.Start()
	s.wg.Add(2)
	go s.read()
	go s.dispatch()
	return nil
}

// Addr describes what the interface is connected to.
func (s *Server) Addr() string {
	return s.stream
}

// Connected tells whether a session with the stream is open now.
func (s *Server) Connected() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current != nil
}

// Shutdown stops reading, lets the items that are with the workload finish
// and their answers reach the sink until ctx is done, then stops the sink.
func (s *Server) Shutdown(ctx context.Context) error {
	s.cancel()
	s.mu.Lock()
	client := s.client
	s.mu.Unlock()
	if client != nil {
		client.Close()
	}
	s.wg.Wait()
	s.buffer.Stop(ctx)
	s.output.Stop(ctx)
	return nil
}

// read keeps a session with the stream open: it connects again when the
// session ends.
func (s *Server) read() {
	defer s.wg.Done()
	unsupported := false
	for {
		err := s.session()
		if s.ctx.Err() != nil {
			return
		}
		wait := s.opts.ReconnectInterval
		if errors.Is(err, ErrNoH264) {
			// Not a stream that went away: this gateway cannot give this
			// video as it is configured to, and trying again changes
			// nothing. It is an error, said once; the stream is looked at
			// again now and then, for a camera that changes its codec.
			wait = s.opts.UnsupportedInterval
			level := slog.LevelError
			if unsupported {
				level = slog.LevelDebug
			}
			unsupported = true
			s.opts.Logger.Log(s.ctx, level, "the video of the RTSP stream cannot be given to the function: it is never called",
				"url", s.stream, "retry_in", wait.String(), "error", err.Error())
		} else {
			unsupported = false
			s.opts.Logger.Warn("RTSP session ended, connecting again",
				"url", s.stream, "retry_in", wait.String(), "error", fmt.Sprint(err))
		}
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// session opens one session with the stream and returns when it is over.
func (s *Server) session() error {
	configuration := s.opts.Configuration
	u, err := base.ParseURL(configuration.RTSPURL)
	if err != nil {
		return fmt.Errorf("parse RTSP URL: %w", err)
	}
	client := &gortsplib.Client{Scheme: u.Scheme, Host: u.Host}
	if err := client.Start(); err != nil {
		return fmt.Errorf("start RTSP client: %w", err)
	}
	defer client.Close()
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		return s.ctx.Err()
	}
	s.client = client
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.client = nil
		s.mu.Unlock()
	}()

	session, _, err := client.Describe(u)
	if err != nil {
		return fmt.Errorf("describe RTSP URL: %w", err)
	}
	// only the media asked for: a stream may carry audio next to its video
	wanted := description.MediaTypeAudio
	if configuration.MediaType == MediaVideo {
		wanted = description.MediaTypeVideo
	}
	var medias []*description.Media
	for _, medi := range session.Medias {
		if medi.Type == wanted {
			medias = append(medias, medi)
		}
	}
	if len(medias) == 0 {
		return fmt.Errorf("the stream has no %s", configuration.MediaType)
	}
	var reader source
	var video format.Format
	if configuration.MediaType == MediaVideo {
		// one video: a camera may offer the same pictures in two formats
		var chosen *description.Media
		reader, chosen, video, err = newVideoSource(configuration, medias)
		medias = []*description.Media{chosen}
	} else {
		reader, err = newAudioSource(configuration, medias)
	}
	if err != nil {
		return err
	}
	defer reader.close()
	if watched, ok := reader.(interface{ setLogger(*slog.Logger) }); ok {
		watched.setLogger(s.opts.Logger)
	}
	for _, medi := range medias {
		if _, err := client.Setup(session.BaseURL, medi, 0, 0); err != nil {
			return fmt.Errorf("setup of the %s: %w", configuration.MediaType, err)
		}
	}
	client.OnPacketRTPAny(func(_ *description.Media, forma format.Format, pkt *rtp.Packet) {
		reader.packet(pkt, forma)
	})
	if _, err := client.Play(nil); err != nil {
		return fmt.Errorf("play RTSP stream: %w", err)
	}

	s.mu.Lock()
	s.current = reader
	s.mu.Unlock()
	if video != nil {
		s.opts.Logger.Info("reading the RTSP stream", "url", s.stream, "media_type", configuration.MediaType,
			"codec", video.Codec(), "video_output", configuration.VideoOutput)
	} else {
		s.opts.Logger.Info("reading the RTSP stream", "url", s.stream, "media_type", configuration.MediaType)
	}
	defer func() {
		s.mu.Lock()
		s.current = nil
		s.mu.Unlock()
	}()
	return client.Wait()
}

// dispatch gives the workload, at every interval, what the open session has
// for it.
func (s *Server) dispatch() {
	defer s.wg.Done()
	configuration := s.opts.Configuration
	ticker := time.NewTicker(time.Duration(configuration.ProcessingInterval) * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		}
		s.mu.Lock()
		reader := s.current
		s.mu.Unlock()
		if reader == nil {
			continue
		}
		ready := reader.emit()
		if ready == nil {
			continue
		}
		fields := map[string]any{"url": s.stream, "media_type": configuration.MediaType}
		for name, value := range ready.fields {
			fields[name] = value
		}
		s.buffer.Offer(&core.Event{
			ID: core.NewEventID(), Interface: Kind, Name: configuration.Name,
			Method: "rtsp", URL: s.stream, ContentType: ready.contentType,
			Fields: fields, Body: ready.body, Timestamp: time.Now(),
		})
	}
}
