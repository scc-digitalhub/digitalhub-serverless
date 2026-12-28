// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package media

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/trace"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline/pipelinetest"
)

func item(text string) *core.Event {
	return &core.Event{ID: core.NewEventID(), Body: []byte(text)}
}

// delivered collects what a buffer delivers.
type delivered struct {
	mu     sync.Mutex
	bodies []string
}

func (d *delivered) deliver(_ context.Context, ev *core.Event, response *core.Response) {
	d.mu.Lock()
	d.bodies = append(d.bodies, string(ev.Body)+"→"+string(response.Body))
	d.mu.Unlock()
}

func (d *delivered) list() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.bodies...)
}

func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("Timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func start(t *testing.T, opts Options) *Buffer {
	t.Helper()
	buffer, err := NewBuffer(opts)
	if err != nil {
		t.Fatal(err)
	}
	buffer.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		buffer.Stop(ctx)
	})
	return buffer
}

func upper(_ context.Context, _ pipeline.Call, ev *core.Event) (*core.Response, error) {
	return &core.Response{StatusCode: 200, Body: bytes.ToUpper(ev.Body)}, nil
}

func droppedCount(t *testing.T, reader *sdkmetric.ManualReader) int64 {
	t.Helper()
	var collected metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &collected); err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, scope := range collected.ScopeMetrics {
		for _, metric := range scope.Metrics {
			if metric.Name != "dh.events.dropped" {
				continue
			}
			for _, point := range metric.Data.(metricdata.Sum[int64]).DataPoints {
				if value, _ := point.Attributes.Value("dh.interface"); value.AsString() != "mjpeg" {
					t.Errorf("A dropped item is counted for interface %q", value.AsString())
				}
				if value, _ := point.Attributes.Value("dh.interface.name"); value.AsString() != "camera" {
					t.Errorf("A dropped item is counted for the interface named %q", value.AsString())
				}
				total += point.Value
			}
		}
	}
	return total
}

func TestItemsReachTheWorkloadAndTheirAnswersTheConsumer(t *testing.T) {
	var out delivered
	var calls []pipeline.Call
	var mu sync.Mutex
	buffer := start(t, Options{
		Interface: "mjpeg", Name: "camera", Item: "frame",
		Pipeline: pipelinetest.Func(func(ctx context.Context, call pipeline.Call, ev *core.Event) (*core.Response, error) {
			mu.Lock()
			calls = append(calls, call)
			mu.Unlock()
			return upper(ctx, call, ev)
		}),
		Deliver: out.deliver,
	})
	for _, text := range []string{"a", "b", "c"} {
		buffer.Offer(item(text))
		// the source is slower than the workload: nothing is replaced
		eventually(t, "the answer to "+text, func() bool { return strings.HasSuffix(strings.Join(out.list(), " "), strings.ToUpper(text)) })
	}
	if got := strings.Join(out.list(), " "); got != "a→A b→B c→C" {
		t.Errorf("Delivered %q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	call := calls[0]
	if call.Interface != "mjpeg" || call.Name != "camera" || call.Operation != "process camera" || call.SpanKind != trace.SpanKindConsumer {
		t.Errorf("Unexpected call: %+v", call)
	}
	attributes := map[string]string{}
	for _, kv := range call.Attributes {
		attributes[string(kv.Key)] = kv.Value.Emit()
	}
	for name, want := range map[string]string{
		"messaging.system": "mjpeg", "messaging.operation.name": "process", "messaging.operation.type": "process",
		"messaging.destination.name": "camera", "messaging.message.body.size": "1", "dh.media.item": "frame",
	} {
		if attributes[name] != want {
			t.Errorf("%s is %q, expected %q", name, attributes[name], want)
		}
	}
}

func TestANewerItemReplacesTheOneThatWaits(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	release := make(chan struct{})
	started := make(chan string, 16)
	var out delivered
	buffer := start(t, Options{
		Interface: "mjpeg", Name: "camera", Item: "frame",
		Pipeline: pipelinetest.Func(func(ctx context.Context, call pipeline.Call, ev *core.Event) (*core.Response, error) {
			started <- string(ev.Body)
			<-release
			return upper(ctx, call, ev)
		}),
		Deliver:       out.deliver,
		MeterProvider: sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)),
	})
	buffer.Offer(item("first"))
	if got := <-started; got != "first" {
		t.Fatalf("The workload was given %q", got)
	}
	// the workload is busy: of what arrives now only the last is kept
	offered := time.Now()
	for _, text := range []string{"second", "third", "fourth"} {
		buffer.Offer(item(text))
	}
	if took := time.Since(offered); took > time.Second {
		t.Errorf("Offering to a busy buffer took %s: a source must never wait", took)
	}
	close(release)
	if got := <-started; got != "fourth" {
		t.Errorf("After the first item the workload was given %q, want the latest", got)
	}
	eventually(t, "both answers", func() bool { return len(out.list()) == 2 })
	if got := strings.Join(out.list(), " "); got != "first→FIRST fourth→FOURTH" {
		t.Errorf("Delivered %q", got)
	}
	if dropped := droppedCount(t, reader); dropped != 2 {
		t.Errorf("dh.events.dropped = %d, want 2 (second and third)", dropped)
	}
}

func TestLanesProcessAtTheSameTimeAndDeliverInOrder(t *testing.T) {
	var out delivered
	var inFlight, peak atomic.Int32
	gates := map[string]chan struct{}{"a": make(chan struct{}), "b": make(chan struct{}), "c": make(chan struct{})}
	started := make(chan string, 3)
	buffer := start(t, Options{
		Lanes: 3,
		Pipeline: pipelinetest.Func(func(ctx context.Context, call pipeline.Call, ev *core.Event) (*core.Response, error) {
			now := inFlight.Add(1)
			for {
				seen := peak.Load()
				if now <= seen || peak.CompareAndSwap(seen, now) {
					break
				}
			}
			started <- string(ev.Body)
			<-gates[string(ev.Body)]
			inFlight.Add(-1)
			return upper(ctx, call, ev)
		}),
		Deliver: out.deliver,
	})
	for _, text := range []string{"a", "b", "c"} {
		buffer.Offer(item(text))
		if got := <-started; got != text {
			t.Fatalf("The workload was given %q, want %q", got, text)
		}
	}
	if peak.Load() != 3 {
		t.Errorf("At most %d items were with the workload at the same time, want 3", peak.Load())
	}
	// the answers come back in the opposite order
	close(gates["c"])
	close(gates["b"])
	time.Sleep(50 * time.Millisecond)
	if got := out.list(); len(got) != 0 {
		t.Errorf("Delivered %v before the answer to the first item", got)
	}
	close(gates["a"])
	eventually(t, "the three answers", func() bool { return len(out.list()) == 3 })
	if got := strings.Join(out.list(), " "); got != "a→A b→B c→C" {
		t.Errorf("Delivered %q, want the order of the items", got)
	}
}

func TestAnItemWaitsForCapacityOfTheWorkload(t *testing.T) {
	// the workload is taken by another interface for the first three tries
	var tries atomic.Int32
	var out delivered
	buffer := start(t, Options{
		RetryInterval: 5 * time.Millisecond,
		Pipeline: pipelinetest.Func(func(ctx context.Context, call pipeline.Call, ev *core.Event) (*core.Response, error) {
			if tries.Add(1) <= 3 {
				return nil, core.ErrBusy
			}
			return upper(ctx, call, ev)
		}),
		Deliver: out.deliver,
	})
	buffer.Offer(item("patient"))
	eventually(t, "the answer", func() bool { return len(out.list()) == 1 })
	if got := out.list()[0]; got != "patient→PATIENT" || tries.Load() != 4 {
		t.Errorf("Delivered %q after %d tries, want the item answered at the fourth", got, tries.Load())
	}
}

func TestAnItemWithoutCapacityGivesWayToANewerOne(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	var busy atomic.Bool
	busy.Store(true)
	refused := make(chan string, 16)
	var out delivered
	buffer := start(t, Options{
		Interface: "mjpeg", Name: "camera",
		RetryInterval: 20 * time.Millisecond,
		Pipeline: pipelinetest.Func(func(ctx context.Context, call pipeline.Call, ev *core.Event) (*core.Response, error) {
			if busy.Load() {
				refused <- string(ev.Body)
				return nil, core.ErrBusy
			}
			return upper(ctx, call, ev)
		}),
		Deliver:       out.deliver,
		MeterProvider: sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)),
	})
	buffer.Offer(item("old"))
	if got := <-refused; got != "old" {
		t.Fatalf("The workload was offered %q", got)
	}
	// while the old item waits for its next try a newer one arrives
	buffer.Offer(item("new"))
	busy.Store(false)
	eventually(t, "an answer", func() bool { return len(out.list()) == 1 })
	time.Sleep(60 * time.Millisecond)
	if got := strings.Join(out.list(), " "); got != "new→NEW" {
		t.Errorf("Delivered %q, want only the newer item", got)
	}
	if dropped := droppedCount(t, reader); dropped != 1 {
		t.Errorf("dh.events.dropped = %d, want 1", dropped)
	}
}

func TestFailuresAndErrorAnswersAreNotDelivered(t *testing.T) {
	log := &syncWriter{}
	var out delivered
	done := make(chan struct{}, 8)
	buffer := start(t, Options{
		Interface: "rtsp", Name: "microphone", Item: "window",
		Logger: slog.New(slog.NewTextHandler(log, nil)),
		Pipeline: pipelinetest.Func(func(ctx context.Context, call pipeline.Call, ev *core.Event) (*core.Response, error) {
			defer func() { done <- struct{}{} }()
			switch string(ev.Body) {
			case "upstream":
				return nil, fmt.Errorf("%w: the worker exited", core.ErrUpstream)
			case "raises":
				return &core.Response{StatusCode: 500, Body: []byte("Traceback ...")}, nil
			case "refuses":
				return &core.Response{StatusCode: 422, Body: []byte("not for me")}, nil
			}
			return upper(ctx, call, ev)
		}),
		Deliver: out.deliver,
	})
	for _, text := range []string{"upstream", "raises", "refuses", "fine"} {
		buffer.Offer(item(text))
		<-done
	}
	eventually(t, "the answer", func() bool { return len(out.list()) == 1 })
	if got := strings.Join(out.list(), " "); got != "fine→FINE" {
		t.Errorf("Delivered %q, want only the answer without an error", got)
	}
	// a failure is logged once, with the number of those that followed it
	// closely held back for the next time
	if text := log.String(); strings.Count(text, "level=WARN") != 1 || !strings.Contains(text, "did not process the window") ||
		!strings.Contains(text, "name=microphone") {
		t.Errorf("Unexpected log:\n%s", text)
	}
}

func TestAStreamedAnswerIsIgnored(t *testing.T) {
	var out delivered
	chunks := make(chan []byte, 2)
	chunks <- []byte("one")
	chunks <- []byte("two")
	close(chunks)
	first := true
	buffer := start(t, Options{
		Pipeline: pipelinetest.Func(func(ctx context.Context, call pipeline.Call, ev *core.Event) (*core.Response, error) {
			if first {
				first = false
				return &core.Response{StatusCode: 200, Stream: chunks}, nil
			}
			return upper(ctx, call, ev)
		}),
		Deliver: out.deliver,
	})
	buffer.Offer(item("streamed"))
	eventually(t, "the stream to be read to its end", func() bool { return len(chunks) == 0 })
	buffer.Offer(item("plain"))
	eventually(t, "the answer", func() bool { return len(out.list()) == 1 })
	if got := out.list()[0]; got != "plain→PLAIN" {
		t.Errorf("Delivered %q", got)
	}
}

func TestStopLetsTheItemInFlightFinish(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	var out delivered
	buffer, err := NewBuffer(Options{
		Pipeline: pipelinetest.Func(func(ctx context.Context, call pipeline.Call, ev *core.Event) (*core.Response, error) {
			close(started)
			<-release
			return upper(ctx, call, ev)
		}),
		Deliver: out.deliver,
	})
	if err != nil {
		t.Fatal(err)
	}
	buffer.Start()
	buffer.Offer(item("in flight"))
	<-started
	buffer.Offer(item("waiting"))

	stopped := make(chan struct{})
	go func() {
		buffer.Stop(context.Background())
		close(stopped)
	}()
	select {
	case <-stopped:
		t.Fatal("Stop returned while an item was with the workload")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-stopped
	// the item in flight was answered and delivered; the one that waited was
	// dropped, and nothing is taken after the stop
	if got := strings.Join(out.list(), " "); got != "in flight→IN FLIGHT" {
		t.Errorf("Delivered %q", got)
	}
	buffer.Offer(item("late"))
	time.Sleep(20 * time.Millisecond)
	if got := len(out.list()); got != 1 {
		t.Errorf("An item offered after the stop was processed")
	}
	buffer.Stop(context.Background()) // a second stop is harmless
}

func TestStopCancelsWhatDoesNotFinishInTime(t *testing.T) {
	started := make(chan struct{})
	var cancelled atomic.Bool
	var out delivered
	buffer, err := NewBuffer(Options{
		Pipeline: pipelinetest.Func(func(ctx context.Context, call pipeline.Call, ev *core.Event) (*core.Response, error) {
			close(started)
			<-ctx.Done()
			cancelled.Store(true)
			return nil, ctx.Err()
		}),
		Deliver: out.deliver,
	})
	if err != nil {
		t.Fatal(err)
	}
	buffer.Start()
	buffer.Offer(item("endless"))
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	begin := time.Now()
	buffer.Stop(ctx)
	if !cancelled.Load() || time.Since(begin) > 2*time.Second {
		t.Errorf("Stop took %s, call cancelled: %v", time.Since(begin), cancelled.Load())
	}
	if got := out.list(); len(got) != 0 {
		t.Errorf("Delivered %v", got)
	}
}

func TestASlowConsumerMakesItemsBeReplacedNotQueued(t *testing.T) {
	release := make(chan struct{})
	var processed atomic.Int32
	var deliveredCount atomic.Int32
	buffer := start(t, Options{
		Lanes: 2,
		Pipeline: pipelinetest.Func(func(ctx context.Context, call pipeline.Call, ev *core.Event) (*core.Response, error) {
			processed.Add(1)
			return upper(ctx, call, ev)
		}),
		Deliver: func(context.Context, *core.Event, *core.Response) {
			deliveredCount.Add(1)
			<-release
		},
	})
	for index := range 50 {
		buffer.Offer(item(fmt.Sprint(index)))
		time.Sleep(time.Millisecond)
	}
	// one answer is with the consumer, one waits behind it: no more than the
	// lanes and the slot hold was taken from the source
	if got := processed.Load(); got > 3 {
		t.Errorf("%d items were processed while the consumer was stuck on the first", got)
	}
	close(release)
	eventually(t, "the consumer to catch up", func() bool { return deliveredCount.Load() == processed.Load() })
}

func TestStartAndStopInAnyOrder(t *testing.T) {
	// a client may arrive while its interface shuts down
	for range 200 {
		buffer, err := NewBuffer(Options{Pipeline: pipelinetest.Func(upper)})
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			buffer.Start()
		}()
		go func() {
			defer wg.Done()
			buffer.Stop(context.Background())
		}()
		wg.Wait()
		buffer.Offer(item("late"))
		buffer.Stop(context.Background())
	}
}

func TestABufferNeedsAPipeline(t *testing.T) {
	if _, err := NewBuffer(Options{}); err == nil {
		t.Error("Expected an error")
	}
}

func TestErrShutdownIsNotAFailureToLog(t *testing.T) {
	log := &syncWriter{}
	done := make(chan struct{})
	buffer := start(t, Options{
		Logger: slog.New(slog.NewTextHandler(log, nil)),
		Pipeline: pipelinetest.Func(func(context.Context, pipeline.Call, *core.Event) (*core.Response, error) {
			defer close(done)
			return nil, core.ErrShutdown
		}),
	})
	buffer.Offer(item("late"))
	<-done
	time.Sleep(10 * time.Millisecond)
	if text := log.String(); text != "" {
		t.Errorf("Unexpected log:\n%s", text)
	}
}

// syncWriter lets a test read a log that lanes write.
type syncWriter struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buffer.Write(p)
}

func (w *syncWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buffer.String()
}
