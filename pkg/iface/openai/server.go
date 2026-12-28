// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package openai implements the openai interface: it puts a server that
// speaks the OpenAI APIs behind the gateway. Every request is relayed
// unchanged, whatever its path; a table of known operations only decides
// what telemetry is produced, so an endpoint the gateway does not know works
// as plain HTTP. The bodies are observed as they pass and never held.
// See docs/design/serverless-gateway.md, section 6.7.1.
package openai

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/relay"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
)

// Kind is the kind of the interface.
const Kind = "openai"

// Values of the observe attribute.
const (
	// ObserveUsage reads the model and the token usage from the bodies.
	ObserveUsage = "usage"
	// ObserveRoute reads nothing of the bodies: the telemetry is that of
	// the path.
	ObserveRoute = "route"
)

// Options configure the interface.
type Options struct {
	// Name is the name of the interface in logs and telemetry.
	Name string
	// Address is where to listen, for example ":8080".
	Address  string
	Upstream core.HTTPUpstream
	Pipeline pipeline.Pipeline
	// Observe is ObserveUsage, the default, or ObserveRoute.
	Observe string
	// Provider names the engine behind the interface, as gen_ai.provider.name
	// of the spans and metrics of the operations it knows; empty to leave
	// the attribute out. The gateway cannot tell which engine it relays to.
	Provider string
	// MaxBodySize bounds a request body; zero means no bound.
	MaxBodySize int64
	Logger      *slog.Logger
	// MeterProvider defaults to the global one.
	MeterProvider metric.MeterProvider
}

// Server is a running openai interface.
type Server struct {
	*relay.HTTP
	bodies bool
	// what every recognised call has: its operation and, when the
	// configuration names it, the provider
	provider []attribute.KeyValue

	duration   metric.Float64Histogram
	firstToken metric.Float64Histogram
	perToken   metric.Float64Histogram
	tokens     metric.Int64Histogram
	skipped    metric.Int64Counter
}

// New returns an interface that is not listening yet.
func New(opts Options) (*Server, error) {
	switch opts.Observe {
	case "":
		opts.Observe = ObserveUsage
	case ObserveUsage, ObserveRoute:
	default:
		return nil, errors.New("invalid openai interface: observe must be usage or route")
	}
	if opts.MeterProvider == nil {
		opts.MeterProvider = otel.GetMeterProvider()
	}
	s := &Server{bodies: opts.Observe == ObserveUsage}
	if opts.Provider != "" {
		s.provider = []attribute.KeyValue{attribute.String(attrProviderName, opts.Provider)}
	}
	// The bucket boundaries are those the conventions advise: the defaults
	// of the SDK are made for milliseconds.
	meter := opts.MeterProvider.Meter(pipeline.ScopeName)
	var err error
	if s.duration, err = meter.Float64Histogram("gen_ai.server.request.duration", metric.WithUnit("s"),
		metric.WithDescription("Generative AI server request duration such as time-to-last byte or last output token"),
		metric.WithExplicitBucketBoundaries(0.01, 0.02, 0.04, 0.08, 0.16, 0.32, 0.64, 1.28, 2.56, 5.12, 10.24, 20.48, 40.96, 81.92)); err != nil {
		return nil, err
	}
	if s.firstToken, err = meter.Float64Histogram("gen_ai.server.time_to_first_token", metric.WithUnit("s"),
		metric.WithDescription("Time to generate first token for successful responses"),
		metric.WithExplicitBucketBoundaries(0.001, 0.005, 0.01, 0.02, 0.04, 0.06, 0.08, 0.1, 0.25, 0.5, 0.75, 1.0, 2.5, 5.0, 7.5, 10.0)); err != nil {
		return nil, err
	}
	if s.perToken, err = meter.Float64Histogram("gen_ai.server.time_per_output_token", metric.WithUnit("s"),
		metric.WithDescription("Time per output token generated after the first token for successful responses"),
		metric.WithExplicitBucketBoundaries(0.01, 0.025, 0.05, 0.075, 0.1, 0.15, 0.2, 0.3, 0.4, 0.5, 0.75, 1.0, 2.5)); err != nil {
		return nil, err
	}
	if s.tokens, err = meter.Int64Histogram("gen_ai.client.token.usage", metric.WithUnit("{token}"),
		metric.WithDescription("Number of input and output tokens used"),
		metric.WithExplicitBucketBoundaries(1, 4, 16, 64, 256, 1024, 4096, 16384, 65536, 262144, 1048576, 4194304, 16777216, 67108864)); err != nil {
		return nil, err
	}
	if s.skipped, err = meter.Int64Counter("dh.gateway.observe.skipped",
		metric.WithDescription("Bodies that could not be observed, by reason")); err != nil {
		return nil, err
	}
	s.HTTP, err = relay.NewHTTP(relay.HTTPOptions{
		Kind: Kind, Name: opts.Name, Address: opts.Address,
		Upstream: opts.Upstream, Pipeline: opts.Pipeline, MaxBodySize: opts.MaxBodySize,
		Describe: s.describe, WriteError: writeError,
		// a realtime session over WebSocket: its messages are counted
		ObserveWebSocket: true,
		Logger:           opts.Logger, MeterProvider: opts.MeterProvider,
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

// describe says what the gateway produces for a request.
func (s *Server) describe(request *http.Request) relay.Exchange {
	known := recognise(request.Method, request.URL.Path)
	if known == nil {
		return relay.Exchange{} // plain HTTP: the method names the call
	}
	began := time.Now()
	exchange := relay.Exchange{
		Operation:  known.name,
		Attributes: append([]attribute.KeyValue{attribute.String(attrOperationName, known.name)}, s.provider...),
	}
	var answer *responseObserver
	var unread string // why the request body is not read, when it is not
	if s.bodies && known.bodies {
		observer, skipped := newRequestObserver(request.Header.Get("Content-Type"), request.Header.Get("Content-Encoding"))
		if observer != nil {
			exchange.RequestObserver = observer
		}
		unread = skipped
		exchange.Response = func(response *http.Response) pipeline.BodyObserver {
			answer = newResponseObserver(began, response)
			return answer
		}
	}
	exchange.Done = func(ctx context.Context, result relay.Result) {
		s.record(ctx, known, answer, unread, result)
	}
	return exchange
}

// record writes the metrics of a call and names its span after the model
// that answered.
func (s *Server) record(ctx context.Context, known *operation, answer *responseObserver, unread string, result relay.Result) {
	// the client may be gone: its context must not drop the measurement
	recordCtx := context.WithoutCancel(ctx)
	attributes := append([]attribute.KeyValue{attribute.String(attrOperationName, known.name)}, s.provider...)
	var read summary
	skipped := func(body, reason string) {
		s.skipped.Add(recordCtx, 1, metric.WithAttributes(
			attribute.String(attrOperationName, known.name), attribute.String("body", body), attribute.String("reason", reason)))
	}
	if unread != "" && result.RequestBytes > 0 {
		skipped("request", unread)
	}
	if answer != nil {
		read = answer.summary()
		for _, reason := range answer.skips() {
			skipped("response", reason)
		}
	}
	// The model the server names, never the one the client asked for: a
	// client can ask for any string, and each would be a new series.
	if read.model != "" {
		attributes = append(attributes, attribute.String(attrResponseModel, read.model))
		trace.SpanFromContext(ctx).SetName(known.name + " " + read.model)
	}
	failed := result.Err != nil || result.Status >= 400
	withError := attributes
	switch {
	case result.Err != nil && core.Reason(result.Err) != "":
		withError = append(attributes[:len(attributes):len(attributes)], attribute.String(attrErrorType, core.Reason(result.Err)))
	case errors.Is(result.Err, relay.ErrInternal):
		// a defect of the gateway is not a client that left
		withError = append(attributes[:len(attributes):len(attributes)], attribute.String(attrErrorType, "internal"))
	case result.Err != nil:
		withError = append(attributes[:len(attributes):len(attributes)], attribute.String(attrErrorType, "client_closed"))
	case result.Status >= 400:
		withError = append(attributes[:len(attributes):len(attributes)], attribute.String(attrErrorType, strconv.Itoa(result.Status)))
	}
	s.duration.Record(recordCtx, result.Duration.Seconds(), metric.WithAttributes(withError...))
	if failed {
		return
	}
	if read.streamed && read.firstData > 0 {
		s.firstToken.Record(recordCtx, read.firstData.Seconds(), metric.WithAttributes(attributes...))
		if read.hasOutput && read.output > 1 && result.Duration > read.firstData {
			s.perToken.Record(recordCtx, (result.Duration-read.firstData).Seconds()/float64(read.output-1), metric.WithAttributes(attributes...))
		}
	}
	if read.hasInput {
		s.tokens.Record(recordCtx, read.input, metric.WithAttributes(append(attributes[:len(attributes):len(attributes)], attribute.String(attrTokenType, "input"))...))
	}
	if read.hasOutput {
		s.tokens.Record(recordCtx, read.output, metric.WithAttributes(append(attributes[:len(attributes):len(attributes)], attribute.String(attrTokenType, "output"))...))
	}
}

// What the gateway says when it fails a request itself, in the words of a
// client of a model server.
var failures = map[string]struct{ kind, message string }{
	"busy":      {"server_error", "The gateway has no capacity for the request: the model server is at its limit of calls in flight."},
	"timeout":   {"server_error", "The model server did not answer within the deadline of the gateway."},
	"upstream":  {"server_error", "The gateway could not reach the model server, or the model server ended the connection."},
	"shutdown":  {"server_error", "The gateway is shutting down."},
	"too_large": {"invalid_request_error", "The request body is larger than the gateway accepts."},
}

// writeError answers with the error body of the OpenAI APIs, so that their
// client libraries report an error of the gateway as they report one of the
// server. The code says that it is the gateway's.
func writeError(w http.ResponseWriter, status int, reason, _ string) {
	failure, known := failures[reason]
	if !known {
		failure.kind, failure.message = "server_error", "The gateway failed to relay the request."
	}
	code := "gateway_error"
	if reason != "" {
		code = "gateway_" + reason
	}
	body, _ := json.Marshal(map[string]any{"error": map[string]any{
		"message": failure.message, "type": failure.kind, "param": nil, "code": code,
	}})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	w.Write(body) // nolint: errcheck
}
