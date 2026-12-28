// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
)

// ScopeName is the instrumentation scope of the gateway's telemetry.
const ScopeName = "digitalhub.serverless.gateway"

// Options configure the common functions.
type Options struct {
	// MaxInFlight bounds the calls in flight; zero means no bound.
	MaxInFlight int
	// QueueTimeout is how long a call waits for capacity before it is
	// rejected as busy.
	QueueTimeout time.Duration
	// Timeout is the deadline of each call; zero means none.
	Timeout time.Duration
	Logger  *slog.Logger
	// AccessLog logs every call at info level instead of debug.
	AccessLog bool
	// ContentCapture puts the beginning of the bodies of a call on its span:
	// see content.go. ContentMaxBytes is how much of each body; zero means
	// DefaultContentMaxBytes.
	ContentCapture  bool
	ContentMaxBytes int
	// TracerProvider and MeterProvider default to the global ones.
	TracerProvider trace.TracerProvider
	MeterProvider  metric.MeterProvider
}

// Gateway is the Pipeline in front of one workload.
type Gateway struct {
	workload core.Workload
	opts     Options
	slots    chan struct{} // nil without a bound

	tracer   trace.Tracer
	upstream metric.Float64Histogram
	waiting  metric.Float64Histogram
	rejected metric.Int64Counter

	mu       sync.Mutex
	draining bool
	inFlight sync.WaitGroup
}

var (
	_ Pipeline        = (*Gateway)(nil)
	_ ContentCapturer = (*Gateway)(nil)
)

// CaptureBody implements ContentCapturer.
func (g *Gateway) CaptureBody(direction Direction, contentType, contentEncoding string) *Capture {
	if !g.opts.ContentCapture {
		return nil
	}
	return newCapture(direction, contentType, contentEncoding, g.opts.ContentMaxBytes)
}

var propagator = propagation.TraceContext{}

// New returns the pipeline of a workload.
func New(workload core.Workload, opts Options) (*Gateway, error) {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.TracerProvider == nil {
		opts.TracerProvider = otel.GetTracerProvider()
	}
	if opts.MeterProvider == nil {
		opts.MeterProvider = otel.GetMeterProvider()
	}
	if opts.ContentMaxBytes <= 0 {
		opts.ContentMaxBytes = DefaultContentMaxBytes
	}
	g := &Gateway{workload: workload, opts: opts, tracer: opts.TracerProvider.Tracer(ScopeName)}
	if opts.MaxInFlight > 0 {
		g.slots = make(chan struct{}, opts.MaxInFlight)
	}
	meter := opts.MeterProvider.Meter(ScopeName)
	var err error
	if g.upstream, err = meter.Float64Histogram("dh.gateway.upstream.duration",
		metric.WithUnit("s"), metric.WithDescription("Time spent in the workload")); err != nil {
		return nil, err
	}
	if g.waiting, err = meter.Float64Histogram("dh.gateway.wait.duration",
		metric.WithUnit("s"), metric.WithDescription("Time a call waited for capacity")); err != nil {
		return nil, err
	}
	if g.rejected, err = meter.Int64Counter("dh.gateway.rejected",
		metric.WithDescription("Calls the gateway answered with an error of its own, by reason")); err != nil {
		return nil, err
	}
	return g, nil
}

// Drain makes the pipeline reject new calls and waits for those in flight
// until ctx is done.
func (g *Gateway) Drain(ctx context.Context) {
	g.mu.Lock()
	g.draining = true
	g.mu.Unlock()
	done := make(chan struct{})
	go func() {
		g.inFlight.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// enter counts a call as in flight, unless the pipeline is draining.
func (g *Gateway) enter() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.draining {
		return core.ErrShutdown
	}
	g.inFlight.Add(1)
	return nil
}

// admit takes a slot, waiting up to the queue timeout when wait is true.
func (g *Gateway) admit(ctx context.Context, wait bool) error {
	if g.slots == nil {
		return nil
	}
	select {
	case g.slots <- struct{}{}:
		return nil
	default:
	}
	if !wait || g.opts.QueueTimeout <= 0 {
		return core.ErrBusy
	}
	timer := time.NewTimer(g.opts.QueueTimeout)
	defer timer.Stop()
	select {
	case g.slots <- struct{}{}:
		return nil
	case <-timer.C:
		return core.ErrBusy
	case <-ctx.Done():
		return callError(ctx.Err())
	}
}

// queueDeadline is until when a call that began at begin may wait for
// capacity: the queue timeout bounds the wait for admission and, after it,
// the wait inside the workload, for a worker that is busy or coming back.
func (g *Gateway) queueDeadline(begin time.Time, wait bool) time.Time {
	if !wait || g.opts.QueueTimeout <= 0 {
		return begin
	}
	return begin.Add(g.opts.QueueTimeout)
}

func (g *Gateway) release() {
	if g.slots != nil {
		<-g.slots
	}
}

// callError turns the end of a context into the gateway's own errors.
func callError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return core.ErrTimeout
	}
	return err
}

// Invoke implements Pipeline.
func (g *Gateway) Invoke(ctx context.Context, call Call, ev *core.Event) (*core.Response, error) {
	return g.invoke(ctx, call, ev, true)
}

// TryInvoke implements Pipeline.
func (g *Gateway) TryInvoke(ctx context.Context, call Call, ev *core.Event) (*core.Response, error) {
	return g.invoke(ctx, call, ev, false)
}

func (g *Gateway) invoke(ctx context.Context, call Call, ev *core.Event, wait bool) (*core.Response, error) {
	begin := time.Now()
	attributes := metric.WithAttributes(attribute.String("dh.interface", call.Interface), attribute.String("dh.interface.name", call.Name))

	// A call that does not wait asks for capacity first, before anything is
	// recorded of it. Its caller asks as often as a source has items, and
	// "not now" is the state of the workload, not an error of the gateway:
	// it leaves no span, no rejection and no line in the access log.
	admitted := false
	if !wait {
		if err := g.enter(); err != nil {
			return nil, err
		}
		if err := g.admit(ctx, false); err != nil {
			g.inFlight.Done()
			return nil, err
		}
		admitted = true
	}

	ctx, span := g.start(ctx, call)
	if !admitted {
		if err := g.enter(); err != nil {
			g.finish(ctx, span, call, begin, 0, 0, 0, err)
			return nil, err
		}
		if err := g.admit(ctx, true); err != nil {
			g.inFlight.Done()
			g.finish(ctx, span, call, begin, time.Since(begin), 0, 0, err)
			return nil, err
		}
	}
	waited := time.Since(begin)
	g.waiting.Record(ctx, waited.Seconds(), attributes)

	callCtx, cancel := ctx, context.CancelFunc(func() {})
	if g.opts.Timeout > 0 {
		callCtx, cancel = context.WithTimeout(ctx, g.opts.Timeout)
	}
	callCtx = core.WithQueueDeadline(callCtx, g.queueDeadline(begin, wait))
	// the bodies of the call, for a span that is recorded
	capturing := g.opts.ContentCapture && span.IsRecording()
	if capturing && len(ev.Body) > 0 {
		sent := g.CaptureBody(RequestBody, ev.ContentType, header(ev.Headers, "Content-Encoding"))
		sent.Write(ev.Body)
		span.SetAttributes(sent.Attributes()...)
	}
	upstreamBegin := time.Now()
	response, err := g.workload.Invoke(callCtx, ev)
	if err != nil {
		err = callError(err)
	}
	var answered *Capture
	if capturing && response != nil {
		answered = g.CaptureBody(ResponseBody, response.ContentType, header(response.Headers, "Content-Encoding"))
		answered.Write(response.Body)
	}
	done := func(streamErr error) {
		if answered != nil {
			span.SetAttributes(answered.Attributes()...)
		}
		upstream := time.Since(upstreamBegin)
		g.upstream.Record(ctx, upstream.Seconds(), attributes)
		cancel()
		g.release()
		g.inFlight.Done()
		status := 0
		if response != nil {
			status = response.StatusCode
		}
		if err == nil {
			err = streamErr
		}
		if !wait && errors.Is(err, core.ErrBusy) {
			// the workload itself had no room for a call that does not wait
			g.decline(ctx, span, call, begin)
			return
		}
		g.finish(ctx, span, call, begin, waited, upstream, status, err)
	}
	if err != nil || response.Stream == nil {
		done(nil)
		return response, err
	}

	// a streamed response: the call lasts until the stream ends
	inner, innerErr := response.Stream, response.StreamErr
	outer := make(chan []byte)
	streamed := *response
	streamed.Stream = outer
	go func() {
		defer close(outer)
		for {
			select {
			case chunk, more := <-inner:
				if !more {
					var streamErr error
					if innerErr != nil {
						streamErr = innerErr()
					}
					done(streamErr)
					return
				}
				if answered != nil {
					answered.Write(chunk)
				}
				select {
				case outer <- chunk:
				case <-callCtx.Done():
					done(callError(callCtx.Err()))
					return
				}
			case <-callCtx.Done():
				done(callError(callCtx.Err()))
				return
			}
		}
	}()
	return &streamed, nil
}

// Stream implements Pipeline.
func (g *Gateway) Stream(ctx context.Context, call Call, fn func(ctx context.Context) (status int, err error)) error {
	begin := time.Now()
	ctx, span := g.start(ctx, call)
	attributes := metric.WithAttributes(attribute.String("dh.interface", call.Interface), attribute.String("dh.interface.name", call.Name))
	if err := g.enter(); err != nil {
		g.finish(ctx, span, call, begin, 0, 0, 0, err)
		return err
	}
	defer g.inFlight.Done()
	if err := g.admit(ctx, true); err != nil {
		g.finish(ctx, span, call, begin, time.Since(begin), 0, 0, err)
		return err
	}
	defer g.release()
	waited := time.Since(begin)
	g.waiting.Record(ctx, waited.Seconds(), attributes)

	callCtx := ctx
	if g.opts.Timeout > 0 {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, g.opts.Timeout)
		defer cancel()
	}
	callCtx = core.WithQueueDeadline(callCtx, g.queueDeadline(begin, true))
	upstreamBegin := time.Now()
	status, err := fn(callCtx)
	if err != nil {
		err = callError(err)
	}
	upstream := time.Since(upstreamBegin)
	g.upstream.Record(ctx, upstream.Seconds(), attributes)
	for _, observer := range []BodyObserver{call.RequestObserver, call.ResponseObserver} {
		if observer != nil {
			span.SetAttributes(observer.Attributes()...)
		}
	}
	g.finish(ctx, span, call, begin, waited, upstream, status, err)
	return err
}

// start opens the span of a call, as a child of the trace the client
// sent, and writes the context of that span to the carrier.
func (g *Gateway) start(ctx context.Context, call Call) (context.Context, trace.Span) {
	if call.Carrier != nil {
		ctx = propagator.Extract(ctx, call.Carrier)
	}
	attributes := append([]attribute.KeyValue{
		attribute.String("dh.interface", call.Interface),
		attribute.String("dh.interface.name", call.Name),
	}, call.Attributes...)
	kind := call.SpanKind
	if kind == trace.SpanKindUnspecified {
		kind = trace.SpanKindServer
	}
	ctx, span := g.tracer.Start(ctx, call.Operation, trace.WithSpanKind(kind), trace.WithAttributes(attributes...))
	if call.Carrier != nil {
		propagator.Inject(ctx, call.Carrier)
	}
	return ctx, span
}

// decline ends the span of a call that did not wait and that the workload had
// no room for. The gateway admitted it, so it has a span; like a call that
// was not admitted it is not an error, not a rejection and not in the access
// log.
func (g *Gateway) decline(ctx context.Context, span trace.Span, call Call, begin time.Time) {
	span.SetAttributes(attribute.Bool("dh.gateway.declined", true))
	span.End()
	g.opts.Logger.Log(ctx, slog.LevelDebug, "call declined: the workload is busy",
		"interface", call.Interface, "name", call.Name, "operation", call.Operation,
		"duration_ms", milliseconds(time.Since(begin)))
}

// finish ends the span of a call, counts a rejection and writes the access log.
func (g *Gateway) finish(ctx context.Context, span trace.Span, call Call, begin time.Time, waited, upstream time.Duration, status int, err error) {
	reason := core.Reason(err)
	if status != 0 && call.StatusAttribute != "" {
		span.SetAttributes(attribute.Int(call.StatusAttribute, status))
	}
	switch {
	case err != nil:
		span.SetStatus(codes.Error, err.Error())
		if reason != "" {
			span.SetAttributes(attribute.String("dh.gateway.error", reason))
			g.rejected.Add(ctx, 1, metric.WithAttributes(
				attribute.String("dh.interface", call.Interface),
				attribute.String("dh.interface.name", call.Name),
				attribute.String("reason", reason)))
		}
	case status >= 500:
		span.SetStatus(codes.Error, "")
	}
	span.End()

	level := slog.LevelDebug
	if g.opts.AccessLog {
		level = slog.LevelInfo
	}
	if !g.opts.Logger.Enabled(ctx, level) {
		return
	}
	attributes := []any{
		"interface", call.Interface, "name", call.Name, "operation", call.Operation, "status", status,
		"duration_ms", milliseconds(time.Since(begin)), "workload_ms", milliseconds(upstream), "wait_ms", milliseconds(waited),
	}
	if spanContext := span.SpanContext(); spanContext.IsValid() {
		attributes = append(attributes, "trace_id", spanContext.TraceID().String(), "span_id", spanContext.SpanID().String())
	}
	if err != nil {
		attributes = append(attributes, "error", err.Error())
	}
	g.opts.Logger.Log(ctx, level, "call", attributes...)
}

func milliseconds(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000
}
