// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"google.golang.org/grpc/codes"
)

func TestErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		err    error
		reason string
		status int
		code   codes.Code
	}{
		{ErrBusy, "busy", http.StatusServiceUnavailable, codes.ResourceExhausted},
		{ErrTimeout, "timeout", http.StatusGatewayTimeout, codes.DeadlineExceeded},
		{context.DeadlineExceeded, "timeout", http.StatusGatewayTimeout, codes.DeadlineExceeded},
		{ErrUpstream, "upstream", http.StatusBadGateway, codes.Unavailable},
		{ErrShutdown, "shutdown", http.StatusServiceUnavailable, codes.Unavailable},
		{ErrTooLarge, "too_large", http.StatusRequestEntityTooLarge, codes.ResourceExhausted},
		{fmt.Errorf("worker 1: %w", ErrUpstream), "upstream", http.StatusBadGateway, codes.Unavailable},
		{errors.New("something else"), "", http.StatusInternalServerError, codes.Internal},
	} {
		if actual := Reason(tc.err); actual != tc.reason {
			t.Errorf("Reason(%v) = %q, expected %q", tc.err, actual, tc.reason)
		}
		if actual := HTTPStatus(tc.err); actual != tc.status {
			t.Errorf("HTTPStatus(%v) = %d, expected %d", tc.err, actual, tc.status)
		}
		if actual := GRPCCode(tc.err); actual != tc.code {
			t.Errorf("GRPCCode(%v) = %v, expected %v", tc.err, actual, tc.code)
		}
	}
}
