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

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/serving"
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
	// Routes name the requests they match; nil for none.
	Routes   *serving.Routes
	Pipeline pipeline.Pipeline
	Logger   *slog.Logger
	// MeterProvider defaults to the global one.
	MeterProvider metric.MeterProvider
}

// Server is a running http interface.
type Server struct {
	opts     Options
	server   *http.Server
	listener net.Listener
	metrics  *serving.HTTPMetrics
}

// New returns an interface that is not listening yet.
func New(opts Options) (*Server, error) {
	if opts.MaxBodySize <= 0 {
		return nil, fmt.Errorf("http interface %q: MaxBodySize must be positive", opts.Name)
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	s := &Server{opts: opts}
	var err error
	if s.metrics, err = serving.NewHTTPMetrics(opts.MeterProvider); err != nil {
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
	request := s.metrics.Begin(r)
	// also for an answer that is cut, which ends with a panic
	defer request.End()
	request.Route = s.opts.Routes.Match(r)
	s.handle(w, r, request)
}

// handle answers one request, and leaves in served the status sent and the
// sizes of the bodies.
func (s *Server) handle(w http.ResponseWriter, r *http.Request, served *serving.Request) {
	var body []byte
	if r.Body != nil && r.Body != http.NoBody {
		reader := http.MaxBytesReader(w, r.Body, s.opts.MaxBodySize)
		var err error
		if body, err = io.ReadAll(reader); err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				served.Status = http.StatusRequestEntityTooLarge
			} else {
				served.Status = http.StatusBadRequest
			}
			served.RequestBytes = int64(len(body))
			w.WriteHeader(served.Status)
			return
		}
	}
	served.RequestBytes = int64(len(body))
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
	attributes := []attribute.KeyValue{
		attribute.String("http.request.method", r.Method),
		attribute.String("url.path", r.URL.Path),
	}
	if served.Route != "" {
		attributes = append(attributes, attribute.String(serving.AttrRoute, served.Route))
	}
	call := pipeline.Call{
		Interface: Kind, Name: s.opts.Name,
		// the path has no bounded set of values: a call is named by its
		// route, when the configuration gives one, and else by the method
		Operation:       serving.Operation(r.Method, served.Route),
		StatusAttribute: "http.response.status_code",
		Attributes:      attributes,
		Carrier:         propagation.HeaderCarrier(r.Header),
	}

	response, err := s.opts.Pipeline.Invoke(r.Context(), call, event)
	if err != nil {
		if reason := core.Reason(err); reason != "" {
			w.Header().Set(core.GatewayErrorHeader, reason)
		}
		if errors.Is(err, context.Canceled) {
			// the client is gone; the status is for the telemetry only
			served.Status = serving.StatusClientClosed
			return
		}
		// no body: the status and the header say everything
		served.Status = core.HTTPStatus(err)
		w.WriteHeader(served.Status)
		return
	}

	header := w.Header()
	for name, value := range response.Headers {
		header.Set(name, value)
	}
	if response.ContentType != "" {
		header.Set("Content-Type", response.ContentType)
	}
	served.Status = response.StatusCode
	if served.Status == 0 {
		served.Status = http.StatusOK
	}
	if response.Stream == nil {
		w.WriteHeader(served.Status)
		written, _ := w.Write(response.Body)
		served.ResponseBytes = int64(written)
		return
	}

	// a streamed response: each chunk is sent as it comes
	w.WriteHeader(served.Status)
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
				return
			}
			written, err := w.Write(chunk)
			served.ResponseBytes += int64(written)
			if err != nil {
				if cut() {
					// the rest is missing: the client is not left to take
					// what it has for the whole
					panic(http.ErrAbortHandler)
				}
				return
			}
			controller.Flush() // nolint: errcheck
		case <-r.Context().Done():
			return
		}
	}
}
