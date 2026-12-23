// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package mjpeg implements the mjpeg interface: the gateway reads a Motion
// JPEG stream over HTTP, as a client of the camera, and gives its frames to
// the workload as events. What the workload answers goes to the sink of the
// interface, if it has one.
package mjpeg

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/media"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
)

// Kind is the kind of the interface.
const Kind = "mjpeg"

// DefaultReconnectInterval is how long the interface waits before it connects
// again to a stream that ended or could not be reached.
const DefaultReconnectInterval = 5 * time.Second

// DefaultMaxFrameSize is the largest frame read from a stream.
const DefaultMaxFrameSize = 32 << 20

// Options configure the interface.
type Options struct {
	Configuration *Configuration
	Pipeline      pipeline.Pipeline
	// Lanes is how many frames are with the workload at the same time.
	// Default 1.
	Lanes int
	// MaxFrameSize bounds a frame; a stream with a larger one is not an MJPEG
	// stream the workload could be given. Default DefaultMaxFrameSize.
	MaxFrameSize int
	// ReconnectInterval defaults to DefaultReconnectInterval.
	ReconnectInterval time.Duration
	// IdleTimeout, when positive, replaces the idle_timeout of the
	// configuration; it is for tests, which cannot wait whole seconds.
	IdleTimeout time.Duration
	Logger      *slog.Logger
	// MeterProvider defaults to the global one.
	MeterProvider metric.MeterProvider
}

// Server is a running mjpeg interface.
type Server struct {
	opts   Options
	source string // the URL without its password
	buffer *media.Buffer
	output *media.Output
	client *http.Client

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu        sync.Mutex
	connected bool
	frames    int64 // frames read since the start
}

// New returns an interface that is not reading yet.
func New(opts Options) (*Server, error) {
	if opts.Configuration == nil || opts.Pipeline == nil {
		return nil, errors.New("mjpeg interface: a configuration and a pipeline are required")
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.MaxFrameSize <= 0 {
		opts.MaxFrameSize = DefaultMaxFrameSize
	}
	if opts.ReconnectInterval <= 0 {
		opts.ReconnectInterval = DefaultReconnectInterval
	}
	configuration := opts.Configuration
	if opts.IdleTimeout <= 0 {
		opts.IdleTimeout = time.Duration(configuration.IdleTimeout) * time.Second
	}
	opts.Logger = opts.Logger.With("interface", Kind, "name", configuration.Name)
	s := &Server{opts: opts, source: media.RedactURL(configuration.URL)}

	var err error
	if s.output, err = media.NewOutput(configuration.Sink, opts.Logger); err != nil {
		return nil, fmt.Errorf("mjpeg interface %q: %w", configuration.Name, err)
	}
	if s.buffer, err = media.NewBuffer(media.Options{
		Interface: Kind, Name: configuration.Name, Operation: "frame",
		Attributes: []attribute.KeyValue{attribute.String("url.full", s.source)},
		Pipeline:   opts.Pipeline, Lanes: opts.Lanes, Deliver: s.output.Deliver,
		Logger: opts.Logger, MeterProvider: opts.MeterProvider,
	}); err != nil {
		return nil, err
	}
	// a stream has no end, so the request has no timeout as a whole; what is
	// bounded is the wait for a connection and for the headers of the answer
	s.client = &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 15 * time.Second}).DialContext,
		TLSHandshakeTimeout:   30 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		DisableCompression:    true,
	}}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	return s, nil
}

// Start starts the sink and reads the stream in the background. A stream
// that cannot be reached does not fail the start: it is tried again.
func (s *Server) Start() error {
	if err := s.output.Start(); err != nil {
		return fmt.Errorf("mjpeg interface %q: starting the sink: %w", s.opts.Configuration.Name, err)
	}
	s.buffer.Start()
	s.wg.Add(1)
	go s.streamFrames()
	return nil
}

// Addr describes what the interface is connected to.
func (s *Server) Addr() string {
	return s.source
}

// Connected tells whether the interface is reading the stream now.
func (s *Server) Connected() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connected
}

// Frames is the number of frames read from the stream since the start.
func (s *Server) Frames() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.frames
}

// Shutdown stops reading, lets the frames that are with the workload finish
// and their answers reach the sink until ctx is done, then stops the sink.
func (s *Server) Shutdown(ctx context.Context) error {
	s.cancel()
	s.wg.Wait()
	s.buffer.Stop(ctx)
	s.output.Stop(ctx)
	s.client.CloseIdleConnections()
	return nil
}

func (s *Server) setConnected(connected bool) {
	s.mu.Lock()
	s.connected = connected
	s.mu.Unlock()
}

// streamFrames reads the stream, and connects again when it ends.
func (s *Server) streamFrames() {
	defer s.wg.Done()
	for {
		err := s.connectAndStream()
		s.setConnected(false)
		if s.ctx.Err() != nil {
			return
		}
		s.opts.Logger.Warn("MJPEG stream ended, connecting again",
			"url", s.source, "retry_in", s.opts.ReconnectInterval.String(), "error", err.Error())
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(s.opts.ReconnectInterval):
		}
	}
}

func (s *Server) connectAndStream() error {
	// the context of this connection, which the idle timer ends
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, s.opts.Configuration.URL, nil)
	if err != nil {
		return err
	}
	response, err := s.client.Do(request)
	if err != nil {
		// the error of the client quotes the URL, password included
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return fmt.Errorf("connecting to the stream: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status code: %d", response.StatusCode)
	}

	// Read the boundary from Content-Type header
	boundary := extractBoundary(response.Header.Get("Content-Type"))
	if boundary == "" {
		s.opts.Logger.Warn("the stream does not name its boundary, using the default", "boundary", defaultBoundary)
		boundary = defaultBoundary
	}
	s.setConnected(true)
	s.opts.Logger.Info("connected to the MJPEG stream", "url", s.source)

	// A stream that is open and sends nothing is not a stream: a camera that
	// hangs, or a proxy that holds its end of the connection, would otherwise
	// be waited for without end. Reading has no deadline of its own, so the
	// connection is cut when no frame arrived for too long, and the caller
	// connects again.
	var idle *time.Timer
	var stalled atomic.Bool
	if s.opts.IdleTimeout > 0 {
		idle = time.AfterFunc(s.opts.IdleTimeout, func() {
			stalled.Store(true)
			cancel()
		})
		defer idle.Stop()
	}

	reader := newFrameReader(response.Body, boundary, s.opts.MaxFrameSize)
	factor := int64(s.opts.Configuration.ProcessingFactor)
	for {
		frame, err := reader.next()
		if err != nil {
			if stalled.Load() {
				return fmt.Errorf("no frame for %s", s.opts.IdleTimeout)
			}
			return err
		}
		if idle != nil {
			idle.Reset(s.opts.IdleTimeout)
		}
		s.mu.Lock()
		s.frames++
		number := s.frames
		s.mu.Unlock()

		// Apply processing factor (skip frames if needed)
		if number%factor != 0 {
			continue
		}
		now := time.Now()
		s.buffer.Offer(&core.Event{
			ID: core.NewEventID(), Interface: Kind, Name: s.opts.Configuration.Name,
			Path: s.source, URL: s.source, ContentType: "image/jpeg",
			Fields: map[string]any{
				"frame_num": number,
				"url":       s.source,
				"timestamp": now.UTC().Format(time.RFC3339Nano),
			},
			Body: frame, Timestamp: now,
		})
	}
}
