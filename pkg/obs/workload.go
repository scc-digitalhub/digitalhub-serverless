// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package obs

import (
	"context"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
)

// WorkloadMetrics are the metrics of the life of the workload, with its kind
// as the attribute dh.workload.kind.
type WorkloadMetrics struct {
	kind      attribute.KeyValue
	restarts  metric.Int64Counter
	abandoned metric.Int64Counter
	startup   metric.Float64Histogram
}

// NewWorkloadMetrics returns the metrics of a workload whose gates are
// given: it records from here on how long each gate takes to pass, and
// whether the gateway is ready. It is called once telemetry is set up, and
// before the first gate is set. A nil provider is the global one.
func NewWorkloadMetrics(kind string, gates *Gates, provider metric.MeterProvider) (*WorkloadMetrics, error) {
	if provider == nil {
		provider = otel.GetMeterProvider()
	}
	meter := provider.Meter(pipeline.ScopeName)
	m := &WorkloadMetrics{kind: attribute.String("dh.workload.kind", kind)}
	var err error
	if m.restarts, err = meter.Int64Counter("dh.workload.restarts", metric.WithUnit("{restart}"),
		metric.WithDescription("Times a process of the workload was started again")); err != nil {
		return nil, err
	}
	if m.abandoned, err = meter.Int64Counter("dh.workload.abandoned", metric.WithUnit("{call}"),
		metric.WithDescription("Calls that nobody waited for any more while a worker still handled them")); err != nil {
		return nil, err
	}
	if m.startup, err = meter.Float64Histogram("dh.workload.startup.duration", metric.WithUnit("s"),
		metric.WithDescription("Time a readiness gate was pending before it passed for the first time")); err != nil {
		return nil, err
	}
	if _, err = meter.Int64ObservableGauge("dh.workload.ready",
		metric.WithDescription("1 while every readiness gate passes, else 0"),
		metric.WithInt64Callback(func(_ context.Context, observer metric.Int64Observer) error {
			var ready int64
			if gates.Ready() {
				ready = 1
			}
			observer.Observe(ready, metric.WithAttributes(m.kind))
			return nil
		})); err != nil {
		return nil, err
	}
	// both start at zero, so that the first event is seen as an increase
	m.restarts.Add(context.Background(), 0, metric.WithAttributes(m.kind))
	m.abandoned.Add(context.Background(), 0, metric.WithAttributes(m.kind))
	gates.onFirstPass(func(gate string, took time.Duration) {
		m.startup.Record(context.Background(), took.Seconds(), metric.WithAttributes(m.kind, attribute.String("dh.gate", gate)))
	})
	return m, nil
}

// Restarted counts a process that was started again.
func (m *WorkloadMetrics) Restarted() {
	m.restarts.Add(context.Background(), 1, metric.WithAttributes(m.kind))
}

// Abandoned counts a call that was given up while a worker handled it.
func (m *WorkloadMetrics) Abandoned() {
	m.abandoned.Add(context.Background(), 1, metric.WithAttributes(m.kind))
}
