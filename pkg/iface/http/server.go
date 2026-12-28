// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package http implements the http interface on the event path: every
// request, whatever its method and path, becomes one event for the workload
// and the answer of the workload becomes the response.
package http

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
)

// Kind is the kind of the interface.
const Kind = "http"

// Options configure the interface.
type Options struct {
	// Name is the name of the interface in events, logs and telemetry.
	Name string
	// Address is where to listen, for example ":8080".
	Address string
	// MaxBodySize bounds a request body; a larger one is answered with 413.
	// It is required: a body is read into memory to become an event.
	MaxBodySize int64
	Pipeline    pipeline.Pipeline
	Logger      *slog.Logger
	// MeterProvider defaults to the global one.
	MeterProvider metric.MeterProvider
}

// Server is a running http interface.
type Server struct {
	opts     Options
	server   *http.Server
	listener net.Listener

	duration     metric.Float64Histogram
	active       metric.Int64UpDownCounter
	requestSize  metric.Int64Histogram
	responseSize metric.Int64Histogram
}

// New returns an interface that is not listening yet.
func New(opts Options) (*Server, error) {
	if opts.MaxBodySize <= 0 {
		return nil, fmt.Errorf("http interface %q: MaxBodySize must be positive", opts.Name)
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.MeterProvider == nil {
		opts.MeterProvider = otel.GetMeterProvider()
	}
	s := &Server{opts: opts}
	meter := opts.MeterProvider.Meter(pipeline.ScopeName)
	var err error
	if s.duration, err = meter.Float64Histogram("http.server.request.duration", metric.WithUnit("s"),
		metric.WithDescription("Duration of HTTP server requests")); err != nil {
		return nil, err
	}
	if s.active, err = meter.Int64UpDownCounter("http.server.active_requests",
		metric.WithDescription("Number of active HTTP server requests")); err != nil {
		return nil, err
	}
	if s.requestSize, err = meter.Int64Histogram("http.server.request.body.size", metric.WithUnit("By"),
		metric.WithDescription("Size of HTTP server request bodies")); err != nil {
		return nil, err
	}
	if s.responseSize, err = meter.Int64Histogram("http.server.response.body.size", metric.WithUnit("By"),
		metric.WithDescription("Size of HTTP server response bodies")); err != nil {
		return nil, err
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	s.server = &http.Server{Handler: http.HandlerFunc(s.serve), Protocols: protocols, ReadHeaderTimeout: 30 * time.Second}
	return s, nil
}

// Start opens the port and serves in the background.
func (s *Server) Start() error {
	listener, err := net.Listen("tcp", s.opts.Address)
	if err != nil {
		return fmt.Errorf("http interface %q: %w", s.opts.Name, err)
	}
	s.listener = listener
	go func() {
		if err := s.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.opts.Logger.Error("http interface stopped", "name", s.opts.Name, "error", err.Error())
		}
	}()
	return nil
}

// Addr is the address the interface listens on, once started.
func (s *Server) Addr() string {
	if s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

// Shutdown stops accepting requests and waits for those in flight until ctx
// is done; then it closes the connections left, which cancels their calls.
func (s *Server) Shutdown(ctx context.Context) error {
	err := s.server.Shutdown(ctx)
	if err != nil {
		s.opts.Logger.Warn("http interface did not shut down in time, closing its connections",
			"name", s.opts.Name, "error", err.Error())
		s.server.Close() // nolint: errcheck
	}
	return err
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	begin := time.Now()
	method := attribute.String("http.request.method", r.Method)
	s.active.Add(r.Context(), 1, metric.WithAttributes(method))
	status, requestBytes, responseBytes := s.handle(w, r)
	s.active.Add(r.Context(), -1, metric.WithAttributes(method))

	attributes := metric.WithAttributes(method, attribute.Int("http.response.status_code", status))
	// the client may be gone: its context must not drop the measurement
	ctx := context.WithoutCancel(r.Context())
	s.duration.Record(ctx, time.Since(begin).Seconds(), attributes)
	s.requestSize.Record(ctx, requestBytes, attributes)
	s.responseSize.Record(ctx, responseBytes, attributes)
}

// handle answers one request and returns the status sent and the sizes of the
// bodies.
func (s *Server) handle(w http.ResponseWriter, r *http.Request) (status int, requestBytes, responseBytes int64) {
	var body []byte
	if r.Body != nil && r.Body != http.NoBody {
		reader := http.MaxBytesReader(w, r.Body, s.opts.MaxBodySize)
		var err error
		if body, err = io.ReadAll(reader); err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return http.StatusRequestEntityTooLarge, int64(len(body)), 0
			}
			w.WriteHeader(http.StatusBadRequest)
			return http.StatusBadRequest, int64(len(body)), 0
		}
	}
	// A request that cannot have a body gives "no body"; any other request
	// gives a body, which may be empty. Functions rely on the difference.
	if body == nil && r.Method != http.MethodGet && r.Method != http.MethodHead {
		body = []byte{}
	}

	headers := make(map[string]string, len(r.Header))
	for name, values := range r.Header {
		headers[name] = strings.Join(values, ", ")
	}
	query := r.URL.Query()
	fields := make(map[string]any, len(query))
	for name, values := range query {
		if len(values) > 0 {
			fields[name] = values[0]
		}
	}
	event := &core.Event{
		ID: core.NewEventID(), Interface: Kind, Name: s.opts.Name,
		Method: r.Method, Path: r.URL.Path, URL: r.URL.RequestURI(),
		Headers: headers, Fields: fields, ContentType: r.Header.Get("Content-Type"),
		Body: body, Timestamp: time.Now(),
	}
	call := pipeline.Call{
		Interface: Kind, Name: s.opts.Name,
		// the path is the function's business and has no bounded set of values
		Operation:       r.Method,
		StatusAttribute: "http.response.status_code",
		Attributes: []attribute.KeyValue{
			attribute.String("http.request.method", r.Method),
			attribute.String("url.path", r.URL.Path),
		},
		Carrier: propagation.HeaderCarrier(r.Header),
	}

	response, err := s.opts.Pipeline.Invoke(r.Context(), call, event)
	if err != nil {
		if reason := core.Reason(err); reason != "" {
			w.Header().Set(core.GatewayErrorHeader, reason)
		}
		status = core.HTTPStatus(err)
		if errors.Is(err, context.Canceled) {
			// the client is gone; the status is for the telemetry only
			return 499, int64(len(body)), 0
		}
		// no body: the status and the header say everything
		w.WriteHeader(status)
		return status, int64(len(body)), 0
	}

	header := w.Header()
	for name, value := range response.Headers {
		header.Set(name, value)
	}
	if response.ContentType != "" {
		header.Set("Content-Type", response.ContentType)
	}
	status = response.StatusCode
	if status == 0 {
		status = http.StatusOK
	}
	if response.Stream == nil {
		w.WriteHeader(status)
		written, _ := w.Write(response.Body)
		return status, int64(len(body)), int64(written)
	}

	// a streamed response: each chunk is sent as it comes
	w.WriteHeader(status)
	controller := http.NewResponseController(w)
	controller.Flush() // nolint: errcheck
	// A stream that the workload ends itself, for a client that reads too
	// slowly, is not held by that client: the write that waits for it is
	// ended, and the connection cut.
	cut := func() bool { return false }
	if response.StreamCut != nil {
		over := make(chan struct{})
		defer close(over)
		go func() {
			select {
			case <-response.StreamCut:
				controller.SetWriteDeadline(time.Now()) // nolint: errcheck
			case <-over:
			}
		}()
		cut = func() bool {
			select {
			case <-response.StreamCut:
				return true
			default:
				return false
			}
		}
	}
	for {
		select {
		case chunk, more := <-response.Stream:
			if !more {
				if response.StreamErr != nil && response.StreamErr() != nil {
					// the rest is missing: cut the connection so the client knows
					panic(http.ErrAbortHandler)
				}
				return status, int64(len(body)), responseBytes
			}
			written, err := w.Write(chunk)
			responseBytes += int64(written)
			if err != nil {
				if cut() {
					// the rest is missing: the client is not left to take
					// what it has for the whole
					panic(http.ErrAbortHandler)
				}
				return status, int64(len(body)), responseBytes
			}
			controller.Flush() // nolint: errcheck
		case <-r.Context().Done():
			return status, int64(len(body)), responseBytes
		}
	}
}
