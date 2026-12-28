/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/

// Package extproc implements the Envoy external processor interface. Envoy
// opens a stream per HTTP exchange and sends its phases; the processor of the
// configured type turns the phases it handles into events for the workload
// and applies the answers to the exchange.
package extproc

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
)

// Kind is the kind of the interface.
const Kind = "extproc"

// processingStatusHeader is the response header with which a function sets
// the status of the answer, when it cannot set the status code itself.
const processingStatusHeader = "X-Processing-Status"

// Options configure the interface.
type Options struct {
	Configuration *Configuration
	Pipeline      pipeline.Pipeline
	Logger        *slog.Logger
	// MeterProvider defaults to the global one.
	MeterProvider metric.MeterProvider
}

// Interface is an extproc interface: the gRPC server and the handler that
// sends events to the workload.
type Interface struct {
	configuration *Configuration
	pipeline      pipeline.Pipeline
	logger        *slog.Logger
	server        *Server
}

// New returns an interface that is not listening yet.
func New(opts Options) (*Interface, error) {
	if opts.Configuration == nil || opts.Pipeline == nil {
		return nil, fmt.Errorf("extproc interface: a configuration and a pipeline are required")
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	ep := &Interface{configuration: opts.Configuration, pipeline: opts.Pipeline, logger: opts.Logger}

	var processor interface {
		RequestProcessor
		Init(opts *ProcessingOptions, nonFlagArgs []string, handler EventHandler) error
	}
	switch opts.Configuration.Type {
	case OperatorTypePre:
		processor = &PreProcessor{}
	case OperatorTypePost:
		processor = &PostProcessor{}
	case OperatorTypeWrap:
		processor = &WrapProcessor{}
	case OperatorTypeObserve:
		processor = &ObserveProcessor{}
	default:
		return nil, fmt.Errorf("extproc interface %q: unknown type %q", opts.Configuration.Name, opts.Configuration.Type)
	}
	if err := processor.Init(opts.Configuration.ProcessingOptions, nil, ep); err != nil {
		return nil, fmt.Errorf("extproc interface %q: %w", opts.Configuration.Name, err)
	}

	serverOptions := DefaultServerOptions()
	serverOptions.MeterProvider = opts.MeterProvider
	if opts.Configuration.GracefulShutdownTimeout != 0 {
		serverOptions.GracefulShutdownTimeout = opts.Configuration.GracefulShutdownTimeout
	}
	if opts.Configuration.MaxConcurrentStreams != 0 {
		serverOptions.MaxConcurrentStreams = opts.Configuration.MaxConcurrentStreams
	}
	server, err := NewServer(serverOptions, processor)
	if err != nil {
		return nil, err
	}
	ep.server = server
	return ep, nil
}

// Start opens the port and serves in the background.
func (ep *Interface) Start() error {
	if err := ep.server.Start(ep.configuration.Port); err != nil {
		return fmt.Errorf("extproc interface %q: %w", ep.configuration.Name, err)
	}
	return nil
}

// Addr is the address the interface listens on, once started.
func (ep *Interface) Addr() string { return ep.server.Addr() }

// Shutdown stops accepting streams and lets the open ones finish, within the
// graceful shutdown timeout of the configuration and until ctx is done.
func (ep *Interface) Shutdown(ctx context.Context) error {
	ep.server.Shutdown(ctx)
	return nil
}

// HandleEvent implements EventHandler: one phase of an exchange becomes one
// event for the workload. The stream of the exchange is the context of the
// call, so a stream that Envoy closes cancels it.
func (ep *Interface) HandleEvent(ctx *RequestContext, body []byte) (*EventResponse, error) {
	headers := map[string]string{}
	if ctx.AllHeaders != nil {
		for name, value := range ctx.AllHeaders.Headers {
			headers[name] = value
		}
		// raw values override the string ones when both exist
		for name, value := range ctx.AllHeaders.RawHeaders {
			headers[name] = string(value)
		}
	}
	fields := make(map[string]any, len(ctx.Query))
	for name, values := range ctx.Query {
		fields[name] = strings.Join(values, ",")
	}
	contentType := headers["content-type"]
	if contentType == "" {
		contentType = headers["Content-Type"]
	}
	if body == nil {
		body = []byte{}
	}
	event := &core.Event{
		ID:          core.NewEventID(),
		Interface:   Kind,
		Name:        ep.configuration.Name,
		Method:      ctx.Method,
		Path:        ctx.Path,
		URL:         ctx.FullPath,
		Headers:     headers,
		Fields:      fields,
		ContentType: contentType,
		Body:        body,
		Timestamp:   ctx.Started,
	}
	call := pipeline.Call{
		Interface: Kind,
		Name:      ep.configuration.Name,
		// the phase is what tells the calls of one exchange apart
		Operation: "extproc phase " + headers[ProcessingPhaseHeader],
		Attributes: []attribute.KeyValue{
			attribute.String("dh.extproc.type", string(ep.configuration.Type)),
			attribute.String("dh.extproc.phase", headers[ProcessingPhaseHeader]),
		},
		Carrier: propagation.MapCarrier(headers),
	}

	callCtx := context.Background()
	if ctx.Context != nil {
		callCtx = ctx.Context
	}
	response, err := ep.pipeline.Invoke(callCtx, call, event)
	if err != nil {
		return nil, err
	}

	status := response.StatusCode
	answer := &EventResponse{Headers: make(map[string]HeaderValue, len(response.Headers)), Body: response.Body}
	for name, value := range response.Headers {
		if strings.EqualFold(name, processingStatusHeader) {
			// the status the function asks for, in place of the default 200
			if parsed, err := strconv.Atoi(value); err == nil {
				status = parsed
			}
			continue
		}
		answer.Headers[name] = HeaderValue{Value: value, RawValue: []byte(value)}
	}
	// 200 means "no status set": the phase decides what the answer is
	if status == http.StatusOK {
		status = 0
	}
	answer.Status = int32(status)
	return answer, nil
}
