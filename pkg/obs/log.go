// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package obs holds what makes the gateway observable: logging, the
// readiness gates with the health endpoint, and the OpenTelemetry setup.
package obs

import (
	"io"
	"log/slog"
	"strings"
)

// NewLogger returns a logger that writes one JSON object per line.
func NewLogger(output io.Writer, level string) *slog.Logger {
	var threshold slog.Level
	switch strings.ToLower(level) {
	case "debug":
		threshold = slog.LevelDebug
	case "warn":
		threshold = slog.LevelWarn
	case "error":
		threshold = slog.LevelError
	default:
		threshold = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(output, &slog.HandlerOptions{Level: threshold}))
}
