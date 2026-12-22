// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"net/http"

	"google.golang.org/grpc/codes"
)

// Errors produced by the gateway itself, as opposed to error responses of the
// workload. They reach the client with a fixed status and the reason in the
// GatewayErrorHeader, so the two cases can be told apart.
var (
	// ErrBusy: no capacity within the queue timeout.
	ErrBusy = errors.New("gateway: no capacity")
	// ErrTimeout: the deadline of the call expired.
	ErrTimeout = errors.New("gateway: deadline exceeded")
	// ErrUpstream: the workload is unreachable or died during the call.
	ErrUpstream = errors.New("gateway: workload unreachable or died")
	// ErrShutdown: the gateway is draining.
	ErrShutdown = errors.New("gateway: shutting down")
	// ErrTooLarge: the event does not fit what the workload can be sent.
	ErrTooLarge = errors.New("gateway: event too large")
	// ErrUnsupported: the workload has no event path. It is a configuration
	// error that validation rejects at startup; it does not reach clients.
	ErrUnsupported = errors.New("gateway: workload does not accept events")
)

// GatewayErrorHeader is the HTTP header, and the gRPC trailer, that carries
// the reason of an error produced by the gateway.
const GatewayErrorHeader = "X-DH-Gateway-Error"

// Reason returns the value of GatewayErrorHeader for an error produced by the
// gateway, or "" for any other error.
func Reason(err error) string {
	switch {
	case errors.Is(err, ErrBusy):
		return "busy"
	case errors.Is(err, ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, ErrUpstream):
		return "upstream"
	case errors.Is(err, ErrShutdown):
		return "shutdown"
	case errors.Is(err, ErrTooLarge):
		return "too_large"
	default:
		return ""
	}
}

// HTTPStatus returns the HTTP status for an error returned by a call.
func HTTPStatus(err error) int {
	switch Reason(err) {
	case "busy", "shutdown":
		return http.StatusServiceUnavailable
	case "timeout":
		return http.StatusGatewayTimeout
	case "upstream":
		return http.StatusBadGateway
	case "too_large":
		return http.StatusRequestEntityTooLarge
	default:
		return http.StatusInternalServerError
	}
}

// GRPCCode returns the gRPC status code for an error returned by a call.
func GRPCCode(err error) codes.Code {
	switch Reason(err) {
	case "busy", "too_large":
		return codes.ResourceExhausted
	case "timeout":
		return codes.DeadlineExceeded
	case "upstream", "shutdown":
		return codes.Unavailable
	default:
		return codes.Internal
	}
}
