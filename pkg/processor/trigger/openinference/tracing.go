/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/

package openinference

import (
	"context"
	"net/http"
	"strings"

	"google.golang.org/grpc/metadata"
)

// traceHeaders are the W3C Trace Context and Baggage headers forwarded to the
// function, so that it can continue the caller's trace. They are passed with
// lowercase names, as gRPC metadata carries them.
var traceHeaders = []string{"traceparent", "tracestate", "baggage"}

// withTraceHeaders adds to the event headers the trace context found by get.
func withTraceHeaders(headers map[string]any, get func(name string) string) map[string]any {
	for _, name := range traceHeaders {
		if value := get(name); value != "" {
			headers[name] = value
		}
	}
	return headers
}

// httpTraceHeaders reads the trace context of a REST request.
func httpTraceHeaders(r *http.Request) func(string) string {
	return func(name string) string {
		return r.Header.Get(name)
	}
}

// grpcTraceHeaders reads the trace context of a gRPC call from its incoming
// metadata. Repeated values are joined with commas, as in HTTP.
func grpcTraceHeaders(ctx context.Context) func(string) string {
	md, _ := metadata.FromIncomingContext(ctx)
	return func(name string) string {
		return strings.Join(md.Get(name), ",")
	}
}
