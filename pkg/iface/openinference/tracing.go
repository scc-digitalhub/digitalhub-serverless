/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/

package openinference

import (
	"context"
	"strings"

	"go.opentelemetry.io/otel/propagation"
	"google.golang.org/grpc/metadata"
)

// traceHeaders are the W3C Trace Context and Baggage headers forwarded to the
// function, so that it can continue the caller's trace. They are passed with
// lowercase names, as gRPC metadata carries them.
var traceHeaders = []string{"traceparent", "tracestate", "baggage"}

// grpcCarrier gives the trace context of a gRPC call, read from its incoming
// metadata, as a carrier. Repeated values are joined with commas, as in HTTP.
// What the pipeline writes to the carrier stays in it.
func grpcCarrier(ctx context.Context) propagation.MapCarrier {
	md, _ := metadata.FromIncomingContext(ctx)
	carrier := propagation.MapCarrier{}
	for _, name := range traceHeaders {
		if values := md.Get(name); len(values) > 0 {
			carrier[name] = strings.Join(values, ",")
		}
	}
	return carrier
}
