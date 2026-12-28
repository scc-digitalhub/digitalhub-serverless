// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package media holds what the interfaces that read a live source share: the
// latest-item buffer in front of the pipeline, and the rolling window of a
// byte stream. A live source does not wait: what cannot be processed in time
// is replaced by what came after it.
package media

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
)

// DefaultRetryInterval is how long an item the workload had no capacity for
// waits before it is offered again.
const DefaultRetryInterval = 250 * time.Millisecond

// Options configure a Buffer.
type Options struct {
	// Interface is the kind of the interface, Name its name in the
	// configuration and Item what one item is called: "frame", "window",
	// "message". They label the calls, the logs and the metrics.
	Interface string
	Name      string
	Item      string
	// Attributes are added to the span of each call.
	Attributes []attribute.KeyValue
	Pipeline   pipeline.Pipeline
	// Lanes is how many calls the buffer keeps in flight. Default 1.
	Lanes int
	// Deliver receives the answer of the workload to an item. It is called
	// for one item at a time, in the order the items were offered, and only
	// for answers with a status below 400. While it runs no other answer is
	// delivered: a slow consumer slows the processing down, and items are
	// then replaced in the buffer instead of piling up behind it.
	Deliver func(ctx context.Context, ev *core.Event, response *core.Response)
	// RetryInterval defaults to DefaultRetryInterval.
	RetryInterval time.Duration
	Logger        *slog.Logger
	// MeterProvider defaults to the global one.
	MeterProvider metric.MeterProvider
}

// Buffer is the one-slot buffer between a live source and the pipeline. The
// source offers items and never waits. An item is sent to the workload at
// once when a lane is free; otherwise it waits in the slot, where a newer
// item replaces it. The pipeline is asked without waiting for capacity: when
// it has none, because other interfaces use the workload, the item goes back
// to the slot and is offered again later, unless a newer one arrived.
type Buffer struct {
	opts    Options
	dropped metric.Int64Counter
	labels  metric.MeasurementOption

	// ctx is the context of the calls; it ends when Stop gives up waiting
	ctx    context.Context
	cancel context.CancelFunc
	quit   chan struct{}
	wg     sync.WaitGroup

	mu       sync.Mutex
	arrived  *sync.Cond
	pending  *core.Event
	stopping bool
	sequence uint64 // of the next item taken

	// answers are delivered in the order the items were taken
	deliverMu sync.Mutex
	finished  map[uint64]outcome
	next      uint64 // sequence of the next answer to deliver

	failures throttle
	replaced throttle
}

type outcome struct {
	ev       *core.Event
	response *core.Response
}

// NewBuffer returns a buffer that is not running yet.
func NewBuffer(opts Options) (*Buffer, error) {
	if opts.Pipeline == nil {
		return nil, errors.New("media: a buffer needs a pipeline")
	}
	if opts.Lanes < 1 {
		opts.Lanes = 1
	}
	if opts.RetryInterval <= 0 {
		opts.RetryInterval = DefaultRetryInterval
	}
	if opts.Item == "" {
		opts.Item = "item"
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.MeterProvider == nil {
		opts.MeterProvider = otel.GetMeterProvider()
	}
	dropped, err := opts.MeterProvider.Meter(pipeline.ScopeName).Int64Counter("dh.events.dropped",
		metric.WithDescription("Items of a live source that were replaced by a newer one before the workload could take them"))
	if err != nil {
		return nil, err
	}
	b := &Buffer{
		opts: opts, dropped: dropped, quit: make(chan struct{}), finished: map[uint64]outcome{},
		labels: metric.WithAttributes(attribute.String("dh.interface", opts.Interface), attribute.String("dh.interface.name", opts.Name)),
	}
	b.arrived = sync.NewCond(&b.mu)
	b.ctx, b.cancel = context.WithCancel(context.Background())
	return b, nil
}

// Start runs the lanes. A buffer that was stopped already stays stopped.
func (b *Buffer) Start() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopping {
		return
	}
	for range b.opts.Lanes {
		b.wg.Add(1)
		go b.lane()
	}
}

// Offer gives an item to the buffer. It never blocks. The buffer keeps ev
// until the workload answered it.
func (b *Buffer) Offer(ev *core.Event) {
	b.mu.Lock()
	if b.stopping {
		b.mu.Unlock()
		return
	}
	replaced := b.pending != nil
	b.pending = ev
	b.mu.Unlock()
	b.arrived.Signal()
	if replaced {
		b.countDropped()
	}
}

// Stop drops the item that is waiting and lets the calls in flight finish,
// and their answers be delivered, until ctx is done; then it cancels them.
// It returns when every lane has returned.
func (b *Buffer) Stop(ctx context.Context) {
	b.mu.Lock()
	if b.stopping {
		b.mu.Unlock()
		b.wg.Wait()
		return
	}
	b.stopping = true
	b.pending = nil
	b.mu.Unlock()
	close(b.quit)
	b.arrived.Broadcast()

	done := make(chan struct{})
	go func() {
		b.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		b.cancel()
		<-done
	}
	b.cancel()
}

// take waits for an item. It returns false when the buffer is stopping.
func (b *Buffer) take() (*core.Event, uint64, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for b.pending == nil && !b.stopping {
		b.arrived.Wait()
	}
	if b.stopping {
		return nil, 0, false
	}
	ev := b.pending
	b.pending = nil
	sequence := b.sequence
	b.sequence++
	return ev, sequence, true
}

// putBack returns to the slot an item the workload had no capacity for. It
// reports false when a newer item is there already: the older one is dropped.
func (b *Buffer) putBack(ev *core.Event) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopping || b.pending != nil {
		return false
	}
	b.pending = ev
	return true
}

// call describes the processing of one item, with the messaging conventions
// of OpenTelemetry: the source is the messaging system, of the kind of the
// interface, its destination has the name of the interface, and the workload
// processes a message of it.
func (b *Buffer) call(ev *core.Event) pipeline.Call {
	attributes := []attribute.KeyValue{
		attribute.String("messaging.system", b.opts.Interface),
		attribute.String("messaging.operation.name", "process"),
		attribute.String("messaging.operation.type", "process"),
		attribute.String("messaging.destination.name", b.opts.Name),
		attribute.String("messaging.message.id", ev.ID),
		attribute.Int("messaging.message.body.size", len(ev.Body)),
		attribute.String("dh.media.item", b.opts.Item),
	}
	return pipeline.Call{
		Interface: b.opts.Interface, Name: b.opts.Name,
		Operation: "process " + b.opts.Name, SpanKind: trace.SpanKindConsumer,
		Attributes: append(attributes, b.opts.Attributes...),
	}
}

func (b *Buffer) lane() {
	defer b.wg.Done()
	for {
		ev, sequence, ok := b.take()
		if !ok {
			return
		}
		response, err := b.opts.Pipeline.TryInvoke(b.ctx, b.call(ev), ev)
		switch {
		case errors.Is(err, core.ErrBusy):
			// the workload is taken by others: the item waits, unless a newer
			// one arrived in the meantime
			kept := b.putBack(ev)
			b.finish(sequence, outcome{})
			if !kept {
				b.countDropped()
				continue
			}
			select {
			case <-b.quit:
				return
			case <-time.After(b.opts.RetryInterval):
			}
		case err != nil:
			b.finish(sequence, outcome{})
			if !errors.Is(err, core.ErrShutdown) && b.ctx.Err() == nil {
				b.failures.log(b.opts.Logger, slog.LevelWarn, "the workload did not process the "+b.opts.Item,
					"interface", b.opts.Interface, "name", b.opts.Name, "error", err.Error())
			}
		case response.StatusCode >= 400:
			b.finish(sequence, outcome{})
			b.failures.log(b.opts.Logger, slog.LevelWarn, "the workload answered the "+b.opts.Item+" with an error",
				"interface", b.opts.Interface, "name", b.opts.Name, "status", response.StatusCode)
		default:
			b.finish(sequence, outcome{ev: ev, response: response})
		}
	}
}

// finish records the outcome of the item with the given sequence and delivers
// every answer that is now next in line.
func (b *Buffer) finish(sequence uint64, result outcome) {
	b.deliverMu.Lock()
	defer b.deliverMu.Unlock()
	b.finished[sequence] = result
	for {
		ready, ok := b.finished[b.next]
		if !ok {
			return
		}
		delete(b.finished, b.next)
		b.next++
		if ready.response == nil || b.opts.Deliver == nil {
			continue
		}
		if ready.response.Stream != nil {
			// a media interface has no use for a streamed answer: let it end
			for range ready.response.Stream {
			}
			b.failures.log(b.opts.Logger, slog.LevelWarn, "the workload answered the "+b.opts.Item+" with a stream, which is ignored",
				"interface", b.opts.Interface, "name", b.opts.Name)
			continue
		}
		b.opts.Deliver(b.ctx, ready.ev, ready.response)
	}
}

func (b *Buffer) countDropped() {
	b.dropped.Add(context.Background(), 1, b.labels)
	b.replaced.log(b.opts.Logger, slog.LevelDebug, "the workload is not keeping up: a "+b.opts.Item+" was replaced by a newer one",
		"interface", b.opts.Interface, "name", b.opts.Name)
}

// throttle keeps a message that may repeat at the rate of a source from
// filling the log: it lets one through every few seconds, with the number of
// those it held back.
type throttle struct {
	mu         sync.Mutex
	last       time.Time
	suppressed int
}

const throttleInterval = 5 * time.Second

func (t *throttle) log(logger *slog.Logger, level slog.Level, message string, attributes ...any) {
	t.mu.Lock()
	now := time.Now()
	if !t.last.IsZero() && now.Sub(t.last) < throttleInterval {
		t.suppressed++
		t.mu.Unlock()
		return
	}
	suppressed := t.suppressed
	t.last, t.suppressed = now, 0
	t.mu.Unlock()
	if suppressed > 0 {
		attributes = append(attributes, "repeated", suppressed)
	}
	logger.Log(context.Background(), level, message, attributes...)
}
