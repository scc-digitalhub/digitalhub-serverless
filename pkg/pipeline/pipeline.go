// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package pipeline defines the common functions the gateway applies to every
// call, whether it is turned into an event or relayed: admission, deadline,
// telemetry, access log, error attribution. It is the frozen contract of
// docs/design/serverless-gateway.md, section 6.5. Gateway implements it.
package pipeline

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
)

// Call describes one call for telemetry and logging.
type Call struct {
	// Interface is the kind of the interface ("openinference") and Name its
	// name in the configuration.
	Interface string
	Name      string
	// Operation is the route or RPC name. It names the span and labels the
	// metrics, so it must have low cardinality: a route template, not a path.
	Operation string
	// SpanKind is the kind of the span: that of a server when it is not
	// set, and of a consumer for an item that the gateway took itself.
	SpanKind trace.SpanKind
	// Attributes are added to the span of the call.
	Attributes []attribute.KeyValue
	// StatusAttribute names the span attribute that receives the status of
	// the answer, for example "http.response.status_code"; empty for none.
	StatusAttribute string
	// Carrier holds the incoming trace context. The pipeline reads the parent
	// from it and writes the context of its own span back, so the interface
	// can forward the carrier to the workload.
	Carrier propagation.TextMapCarrier
	// Observers see the relayed bodies of a Stream call. Their attributes are
	// added to the span and the metrics when the call ends.
	RequestObserver  BodyObserver
	ResponseObserver BodyObserver
}

// Pipeline wraps calls to the workload with the common functions.
type Pipeline interface {
	// Invoke is the event path. It waits for capacity up to the queue timeout
	// and returns core.ErrBusy after it.
	Invoke(ctx context.Context, call Call, ev *core.Event) (*core.Response, error)
	// TryInvoke is Invoke without waiting: it returns core.ErrBusy at once
	// when there is no capacity. Used by the media interfaces, which ask as
	// often as their source has items. That answer is not a failure of the
	// gateway and is not recorded as one: it is no error span, it is not
	// counted as a rejection and it is not in the access log. What a busy
	// workload means is for the caller to say (dh.events.dropped).
	TryInvoke(ctx context.Context, call Call, ev *core.Event) (*core.Response, error)
	// Stream is the stream path: fn relays the protocol to the workload and
	// returns the status it relayed (an HTTP status or a gRPC code) or the
	// error that broke the relay. The ctx given to fn carries the span and the
	// deadline of the call.
	Stream(ctx context.Context, call Call, fn func(ctx context.Context) (status int, err error)) error
}

// BodyObserver sees the bytes of a relayed body as they pass. It cannot
// change or delay what is relayed: Write must not block and must not keep p.
// A failure to understand the body leaves attributes unset and never fails
// the call.
type BodyObserver interface {
	Write(p []byte)
	// Attributes is read once, when the call ends.
	Attributes() []attribute.KeyValue
}
