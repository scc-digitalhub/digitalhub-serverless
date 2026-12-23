// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
)

// fakeWorkload answers after a delay, or as invoke says.
type fakeWorkload struct {
	delay  time.Duration
	invoke func(ctx context.Context, ev *core.Event) (*core.Response, error)
}

func (f *fakeWorkload) Invoke(ctx context.Context, ev *core.Event) (*core.Response, error) {
	if f.invoke != nil {
		return f.invoke(ctx, ev)
	}
	select {
	case <-time.After(f.delay):
		return &core.Response{StatusCode: 200, Body: []byte("ok")}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (f *fakeWorkload) Ready(context.Context) error { return nil }
func (f *fakeWorkload) Close(context.Context) error { return nil }

var testCall = Call{Interface: "http", Name: "api", Operation: "GET", StatusAttribute: "http.response.status_code"}

func newGateway(t *testing.T, workload core.Workload, opts Options) *Gateway {
	t.Helper()
	gateway, err := New(workload, opts)
	if err != nil {
		t.Fatal(err)
	}
	return gateway
}

func TestInvokePassesTheAnswerThrough(t *testing.T) {
	gateway := newGateway(t, &fakeWorkload{}, Options{})
	response, err := gateway.Invoke(context.Background(), testCall, &core.Event{ID: "1"})
	if err != nil || response.StatusCode != 200 || string(response.Body) != "ok" {
		t.Fatalf("Unexpected answer: %+v, %v", response, err)
	}
}

func TestBusyAfterTheQueueTimeout(t *testing.T) {
	gateway := newGateway(t, &fakeWorkload{delay: 500 * time.Millisecond}, Options{MaxInFlight: 1, QueueTimeout: 100 * time.Millisecond})
	first := make(chan error, 1)
	go func() {
		_, err := gateway.Invoke(context.Background(), testCall, &core.Event{ID: "1"})
		first <- err
	}()
	time.Sleep(50 * time.Millisecond)

	begin := time.Now()
	if _, err := gateway.TryInvoke(context.Background(), testCall, &core.Event{ID: "2"}); !errors.Is(err, core.ErrBusy) {
		t.Errorf("TryInvoke: expected busy, got %v", err)
	}
	if time.Since(begin) > 50*time.Millisecond {
		t.Error("TryInvoke waited")
	}
	begin = time.Now()
	if _, err := gateway.Invoke(context.Background(), testCall, &core.Event{ID: "3"}); !errors.Is(err, core.ErrBusy) {
		t.Errorf("Invoke: expected busy, got %v", err)
	}
	if waited := time.Since(begin); waited < 90*time.Millisecond || waited > 400*time.Millisecond {
		t.Errorf("Invoke should wait for the queue timeout, waited %s", waited)
	}
	if err := <-first; err != nil {
		t.Errorf("The first call failed: %v", err)
	}
	// capacity is back
	if _, err := gateway.Invoke(context.Background(), testCall, &core.Event{ID: "4"}); err != nil {
		t.Errorf("Expected capacity after the first call: %v", err)
	}
}

func TestACallWaitsForCapacityWithinTheQueueTimeout(t *testing.T) {
	gateway := newGateway(t, &fakeWorkload{delay: 100 * time.Millisecond}, Options{MaxInFlight: 1, QueueTimeout: 2 * time.Second})
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := gateway.Invoke(context.Background(), testCall, &core.Event{}); err != nil {
				t.Errorf("Unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()
}

func TestTimeout(t *testing.T) {
	gateway := newGateway(t, &fakeWorkload{delay: time.Second}, Options{Timeout: 50 * time.Millisecond})
	if _, err := gateway.Invoke(context.Background(), testCall, &core.Event{}); !errors.Is(err, core.ErrTimeout) {
		t.Errorf("Expected a timeout, got %v", err)
	}
}

func TestClientCancellationReachesTheWorkload(t *testing.T) {
	gateway := newGateway(t, &fakeWorkload{delay: 5 * time.Second}, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	begin := time.Now()
	if _, err := gateway.Invoke(ctx, testCall, &core.Event{}); !errors.Is(err, context.Canceled) {
		t.Errorf("Expected a cancellation, got %v", err)
	}
	if time.Since(begin) > time.Second {
		t.Error("The workload was not interrupted")
	}
}

func TestDrain(t *testing.T) {
	gateway := newGateway(t, &fakeWorkload{delay: 200 * time.Millisecond}, Options{})
	result := make(chan error, 1)
	go func() {
		_, err := gateway.Invoke(context.Background(), testCall, &core.Event{})
		result <- err
	}()
	time.Sleep(50 * time.Millisecond)
	begin := time.Now()
	gateway.Drain(context.Background())
	if time.Since(begin) < 100*time.Millisecond {
		t.Error("Drain did not wait for the call in flight")
	}
	if err := <-result; err != nil {
		t.Errorf("The call in flight failed: %v", err)
	}
	if _, err := gateway.Invoke(context.Background(), testCall, &core.Event{}); !errors.Is(err, core.ErrShutdown) {
		t.Errorf("Expected a shutdown error while draining, got %v", err)
	}
}

func TestAStreamHoldsItsSlotUntilItEnds(t *testing.T) {
	chunks := make(chan []byte)
	gateway := newGateway(t, &fakeWorkload{invoke: func(context.Context, *core.Event) (*core.Response, error) {
		return &core.Response{StatusCode: 200, Stream: chunks}, nil
	}}, Options{MaxInFlight: 1})
	response, err := gateway.Invoke(context.Background(), testCall, &core.Event{})
	if err != nil || response.Stream == nil {
		t.Fatalf("Expected a stream: %+v, %v", response, err)
	}
	if _, err := gateway.TryInvoke(context.Background(), testCall, &core.Event{}); !errors.Is(err, core.ErrBusy) {
		t.Errorf("Expected busy while the stream is open, got %v", err)
	}
	go func() {
		chunks <- []byte("a")
		chunks <- []byte("b")
		close(chunks)
	}()
	var body []byte
	for chunk := range response.Stream {
		body = append(body, chunk...)
	}
	if string(body) != "ab" {
		t.Errorf("Unexpected stream %q", body)
	}
	// the slot is released just after the stream is closed
	deadline := time.Now().Add(time.Second)
	for {
		chunks = make(chan []byte)
		close(chunks)
		if _, err := gateway.TryInvoke(context.Background(), testCall, &core.Event{}); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("The slot was not released after the stream")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTelemetry(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	var log bytes.Buffer
	var workloadTrace trace.SpanContext
	gateway := newGateway(t, &fakeWorkload{invoke: func(ctx context.Context, ev *core.Event) (*core.Response, error) {
		workloadTrace = trace.SpanContextFromContext(ctx)
		if ev.ID == "busy" {
			return nil, core.ErrUpstream
		}
		return &core.Response{StatusCode: 201}, nil
	}}, Options{
		TracerProvider: tracerProvider, MeterProvider: meterProvider, AccessLog: true,
		Logger: slog.New(slog.NewJSONHandler(&log, nil)),
	})

	// the client sends a trace: the span of the gateway is its child, and the workload sees that span
	carrier := propagation.MapCarrier{"traceparent": "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"}
	call := testCall
	call.Carrier = carrier
	call.Attributes = []attribute.KeyValue{attribute.String("http.request.method", "GET")}
	if _, err := gateway.Invoke(context.Background(), call, &core.Event{ID: "1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := gateway.Invoke(context.Background(), testCall, &core.Event{ID: "busy"}); !errors.Is(err, core.ErrUpstream) {
		t.Fatalf("Expected an upstream error, got %v", err)
	}

	ended := spans.Ended()
	if len(ended) != 2 {
		t.Fatalf("Expected 2 spans, got %d", len(ended))
	}
	first := ended[0]
	if first.Name() != "GET" || first.SpanKind() != trace.SpanKindServer ||
		first.SpanContext().TraceID().String() != "0af7651916cd43dd8448eb211c80319c" ||
		first.Parent().SpanID().String() != "b7ad6b7169203331" {
		t.Errorf("Unexpected span: %s %s trace %s parent %s", first.Name(), first.SpanKind(), first.SpanContext().TraceID(), first.Parent().SpanID())
	}
	attributes := map[string]string{}
	for _, kv := range first.Attributes() {
		attributes[string(kv.Key)] = kv.Value.Emit()
	}
	if attributes["http.response.status_code"] != "201" || attributes["dh.interface"] != "http" || attributes["http.request.method"] != "GET" {
		t.Errorf("Unexpected span attributes: %v", attributes)
	}
	if !strings.Contains(carrier["traceparent"], first.SpanContext().SpanID().String()) {
		t.Errorf("The carrier should hold the gateway's span, got %s", carrier["traceparent"])
	}
	if ended[1].Status().Code != codes.Error {
		t.Errorf("Expected the failed call to have an error status, got %v", ended[1].Status())
	}
	if !workloadTrace.IsValid() {
		t.Error("The workload did not receive the span context")
	}

	var collected metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &collected); err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, scope := range collected.ScopeMetrics {
		if scope.Scope.Name != ScopeName {
			t.Errorf("Unexpected scope %q", scope.Scope.Name)
		}
		for _, m := range scope.Metrics {
			names[m.Name] = true
		}
	}
	for _, name := range []string{"dh.gateway.upstream.duration", "dh.gateway.wait.duration", "dh.gateway.rejected"} {
		if !names[name] {
			t.Errorf("Metric %s was not recorded; got %v", name, names)
		}
	}
	if lines := strings.Count(log.String(), `"msg":"call"`); lines != 2 {
		t.Errorf("Expected 2 access log lines, got %d:\n%s", lines, log.String())
	}
	if !strings.Contains(log.String(), `"trace_id":"0af7651916cd43dd8448eb211c80319c"`) || !strings.Contains(log.String(), `"status":201`) {
		t.Errorf("Unexpected access log:\n%s", log.String())
	}
}

func TestStreamPath(t *testing.T) {
	gateway := newGateway(t, &fakeWorkload{}, Options{MaxInFlight: 1, Timeout: 50 * time.Millisecond})
	if err := gateway.Stream(context.Background(), testCall, func(context.Context) (int, error) { return 200, nil }); err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	err := gateway.Stream(context.Background(), testCall, func(ctx context.Context) (int, error) {
		<-ctx.Done()
		return 0, ctx.Err()
	})
	if !errors.Is(err, core.ErrTimeout) {
		t.Errorf("Expected a timeout on the stream path, got %v", err)
	}
}

func TestTheQueueDeadlineReachesTheWorkload(t *testing.T) {
	var deadline time.Time
	var bounded bool
	gateway := newGateway(t, &fakeWorkload{invoke: func(ctx context.Context, _ *core.Event) (*core.Response, error) {
		deadline, bounded = core.QueueDeadline(ctx)
		return &core.Response{StatusCode: 200}, nil
	}}, Options{QueueTimeout: 2 * time.Second})

	begin := time.Now()
	if _, err := gateway.Invoke(context.Background(), testCall, &core.Event{}); err != nil {
		t.Fatal(err)
	}
	if !bounded || deadline.Before(begin.Add(1900*time.Millisecond)) || deadline.After(time.Now().Add(2*time.Second)) {
		t.Errorf("Invoke: expected a queue deadline 2 s after the start of the call, got %v (%v)", deadline.Sub(begin), bounded)
	}
	// a call that must not wait gives the workload no time to queue it either
	if _, err := gateway.TryInvoke(context.Background(), testCall, &core.Event{}); err != nil {
		t.Fatal(err)
	}
	if !bounded || deadline.After(time.Now()) {
		t.Errorf("TryInvoke: expected a queue deadline that has passed, got %v", time.Until(deadline))
	}
}

// busyWorkload honours the queue deadline as a pool does.
func TestBusyFromTheWorkloadIsCountedAsARejection(t *testing.T) {
	gateway := newGateway(t, &fakeWorkload{invoke: func(ctx context.Context, _ *core.Event) (*core.Response, error) {
		deadline, _ := core.QueueDeadline(ctx)
		time.Sleep(time.Until(deadline))
		return nil, core.ErrBusy
	}}, Options{QueueTimeout: 100 * time.Millisecond})
	begin := time.Now()
	if _, err := gateway.Invoke(context.Background(), testCall, &core.Event{}); !errors.Is(err, core.ErrBusy) {
		t.Errorf("Expected busy, got %v", err)
	}
	if waited := time.Since(begin); waited < 90*time.Millisecond || waited > time.Second {
		t.Errorf("Expected to wait the queue timeout, waited %s", waited)
	}
}

// rejections sums dh.gateway.rejected over all its attributes.
func rejections(t *testing.T, reader *sdkmetric.ManualReader) int64 {
	t.Helper()
	var collected metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &collected); err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name == "dh.gateway.rejected" {
				for _, point := range m.Data.(metricdata.Sum[int64]).DataPoints {
					total += point.Value
				}
			}
		}
	}
	return total
}

// A media interface asks for capacity at the rate of its source. "Not now" is
// the state of the workload: it must not look like a gateway that fails.
func TestACallThatDoesNotWaitIsNotAnErrorWhenTheWorkloadIsBusy(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	reader := sdkmetric.NewManualReader()
	var log bytes.Buffer
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	// what the workload does with a call; the test changes it between calls
	answer := "hold"
	gateway := newGateway(t, &fakeWorkload{invoke: func(context.Context, *core.Event) (*core.Response, error) {
		switch answer {
		case "busy":
			return nil, core.ErrBusy
		case "hold":
			started <- struct{}{}
			<-release
		}
		return &core.Response{StatusCode: 200}, nil
	}}, Options{
		MaxInFlight: 1, QueueTimeout: 50 * time.Millisecond, AccessLog: true,
		TracerProvider: sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)),
		MeterProvider:  sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)),
		Logger:         slog.New(slog.NewJSONHandler(&log, nil)),
	})

	// the only slot is taken
	done := make(chan struct{})
	go func() {
		defer close(done)
		gateway.Invoke(context.Background(), testCall, &core.Event{}) // nolint: errcheck
	}()
	<-started
	for range 100 {
		if _, err := gateway.TryInvoke(context.Background(), testCall, &core.Event{}); !errors.Is(err, core.ErrBusy) {
			t.Fatalf("Expected busy, got %v", err)
		}
	}
	if ended := spans.Ended(); len(ended) != 0 {
		t.Errorf("%d spans for calls that were not admitted", len(ended))
	}
	if count := rejections(t, reader); count != 0 {
		t.Errorf("dh.gateway.rejected = %d for calls that did not wait", count)
	}
	if log.Len() != 0 {
		t.Errorf("Unexpected access log:\n%s", log.String())
	}

	// a call that waits and is turned away is a rejection, as before
	if _, err := gateway.Invoke(context.Background(), testCall, &core.Event{}); !errors.Is(err, core.ErrBusy) {
		t.Fatalf("Expected busy, got %v", err)
	}
	if count := rejections(t, reader); count != 1 {
		t.Errorf("dh.gateway.rejected = %d after a call that waited in vain, want 1", count)
	}
	close(release)
	<-done

	// The gateway has room but the workload has not: the call was admitted,
	// so it has a span, which is not an error either.
	before := len(spans.Ended())
	log.Reset()
	answer = "busy"
	if _, err := gateway.TryInvoke(context.Background(), testCall, &core.Event{}); !errors.Is(err, core.ErrBusy) {
		t.Fatalf("Expected busy, got %v", err)
	}
	ended := spans.Ended()
	if len(ended) != before+1 {
		t.Fatalf("%d spans for an admitted call", len(ended)-before)
	}
	declined := ended[len(ended)-1]
	marked := false
	for _, kv := range declined.Attributes() {
		if kv.Key == "dh.gateway.declined" && kv.Value.AsBool() {
			marked = true
		}
	}
	if declined.Status().Code == codes.Error || !marked {
		t.Errorf("The span of a declined call has status %v, marked as declined: %v", declined.Status(), marked)
	}
	if count := rejections(t, reader); count != 1 {
		t.Errorf("dh.gateway.rejected = %d after a declined call, want it unchanged", count)
	}
	if strings.Contains(log.String(), `"msg":"call"`) {
		t.Errorf("A declined call is in the access log:\n%s", log.String())
	}
	// and its slot is free again
	answer = "answer"
	if _, err := gateway.TryInvoke(context.Background(), testCall, &core.Event{}); err != nil {
		t.Errorf("The slot of a declined call was not released: %v", err)
	}
}
