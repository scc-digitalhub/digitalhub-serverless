// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package serving holds what the interfaces that listen have in common: the
// metrics of the HTTP requests and of the gRPC calls they serve, with the
// names of the OpenTelemetry conventions, and the route templates that name
// requests (docs/design/serverless-gateway.md, section 6.10).
package serving

import (
	"context"
	"io"
	"net/http"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
)

// StatusClientClosed is the status recorded, and never sent, for a request
// whose client went away before the answer.
const StatusClientClosed = 499

// AttrRoute is the attribute of the route template of a request, on its span
// and in the metrics.
const AttrRoute = "http.route"

// HTTPMetrics records the http.server.* metrics of an interface.
type HTTPMetrics struct {
	duration     metric.Float64Histogram
	active       metric.Int64UpDownCounter
	requestSize  metric.Int64Histogram
	responseSize metric.Int64Histogram
}

// NewHTTPMetrics returns the instruments. A nil provider is the global one.
func NewHTTPMetrics(provider metric.MeterProvider) (*HTTPMetrics, error) {
	if provider == nil {
		provider = otel.GetMeterProvider()
	}
	meter := provider.Meter(pipeline.ScopeName)
	m := &HTTPMetrics{}
	var err error
	if m.duration, err = meter.Float64Histogram("http.server.request.duration", metric.WithUnit("s"),
		metric.WithDescription("Duration of HTTP server requests")); err != nil {
		return nil, err
	}
	if m.active, err = meter.Int64UpDownCounter("http.server.active_requests",
		metric.WithDescription("Number of active HTTP server requests")); err != nil {
		return nil, err
	}
	if m.requestSize, err = meter.Int64Histogram("http.server.request.body.size", metric.WithUnit("By"),
		metric.WithDescription("Size of HTTP server request bodies")); err != nil {
		return nil, err
	}
	if m.responseSize, err = meter.Int64Histogram("http.server.response.body.size", metric.WithUnit("By"),
		metric.WithDescription("Size of HTTP server response bodies")); err != nil {
		return nil, err
	}
	return m, nil
}

// Request is a request that is being served.
type Request struct {
	metrics *HTTPMetrics
	ctx     context.Context
	method  attribute.KeyValue
	begin   time.Time

	// What is known of the request when it ends. Route is its template,
	// empty when it has none.
	Route         string
	Status        int
	RequestBytes  int64
	ResponseBytes int64
}

// Begin counts a request as active. End must be called when it is over.
func (m *HTTPMetrics) Begin(r *http.Request) *Request {
	request := &Request{
		metrics: m, begin: time.Now(), method: attribute.String("http.request.method", r.Method),
		// the client may be gone at the end: its context must not drop the
		// measurement
		ctx: context.WithoutCancel(r.Context()),
	}
	m.active.Add(request.ctx, 1, metric.WithAttributes(request.method))
	return request
}

// End records the request.
func (r *Request) End() {
	r.metrics.active.Add(r.ctx, -1, metric.WithAttributes(r.method))
	attributes := []attribute.KeyValue{r.method, attribute.Int("http.response.status_code", r.Status)}
	if r.Route != "" {
		attributes = append(attributes, attribute.String(AttrRoute, r.Route))
	}
	labels := metric.WithAttributes(attributes...)
	r.metrics.duration.Record(r.ctx, time.Since(r.begin).Seconds(), labels)
	r.metrics.requestSize.Record(r.ctx, r.RequestBytes, labels)
	r.metrics.responseSize.Record(r.ctx, r.ResponseBytes, labels)
}

// Handler records the requests that next serves. route gives the template of
// a request, or "" for none.
func (m *HTTPMetrics) Handler(next http.Handler, route func(r *http.Request) string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := m.Begin(r)
		request.Route = route(r)
		writer := &countingWriter{ResponseWriter: w}
		body := &countingBody{ReadCloser: r.Body}
		defer func() {
			request.Status = writer.status
			if request.Status == 0 {
				// nothing was written: the client left, or the server
				// answers for the handler
				request.Status = http.StatusOK
				if r.Context().Err() != nil {
					request.Status = StatusClientClosed
				}
			}
			request.RequestBytes, request.ResponseBytes = body.bytes, writer.bytes
			request.End()
		}()
		// the request of the server stays as it is: it looks at its own
		// body when the handler returns
		counted := *r
		if r.Body != nil && r.Body != http.NoBody {
			counted.Body = body
		}
		next.ServeHTTP(writer, &counted)
	})
}

type countingWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *countingWriter) WriteHeader(status int) {
	if w.status == 0 && (status < 100 || status > 199) {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *countingWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

// Unwrap gives http.ResponseController the writer behind this one.
func (w *countingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

type countingBody struct {
	io.ReadCloser
	bytes int64
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.bytes += int64(n)
	return n, err
}
