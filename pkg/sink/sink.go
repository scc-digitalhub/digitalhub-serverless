// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package sink sends what a function answers to the items of a media
// interface somewhere else: an RTSP or MJPEG stream that clients read, a
// WebSocket or a webhook the gateway writes to.
package sink

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/sink/mjpeg"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/sink/rtsp"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/sink/webhook"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/sink/websocket"
)

// Sink is where the answers of the workload go.
type Sink interface {
	// Start opens what the sink needs: a port, a connection.
	Start() error
	// Stop closes it, waiting for what is in progress until ctx is done.
	Stop(ctx context.Context) error
	// Write sends one answer. Calls do not overlap.
	Write(ctx context.Context, data []byte, metadata map[string]any) error
	// Kind is the kind of the sink: "rtsp", "mjpeg", "websocket", "webhook".
	Kind() string
}

// Kinds are the kinds of sink, in the order of the documentation.
var Kinds = []string{rtsp.Kind, mjpeg.Kind, websocket.Kind, webhook.Kind}

// New returns the sink that attributes describe: a JSON object with the kind
// and, next to it, the attributes of that kind. The sink is not started.
func New(attributes json.RawMessage, logger *slog.Logger) (Sink, error) {
	var common struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(attributes, &common); err != nil {
		return nil, fmt.Errorf("invalid sink: %w", err)
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	logger = logger.With("sink", common.Kind)
	switch common.Kind {
	case rtsp.Kind:
		return rtsp.New(attributes, logger)
	case mjpeg.Kind:
		return mjpeg.New(attributes, logger)
	case websocket.Kind:
		return websocket.New(attributes, logger)
	case webhook.Kind:
		return webhook.New(attributes, logger)
	case "":
		return nil, fmt.Errorf("invalid sink: kind is required")
	default:
		return nil, fmt.Errorf("invalid sink: unknown kind %q", common.Kind)
	}
}
