// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package media

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/url"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/sink"
)

// Output sends the answers of the workload to the sink of an interface, if it
// has one.
type Output struct {
	sink     sink.Sink
	logger   *slog.Logger
	failures throttle
}

// NewOutput returns the output for the sink that attributes describe; without
// attributes the answers go nowhere. The sink is not started.
func NewOutput(attributes json.RawMessage, logger *slog.Logger) (*Output, error) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	output := &Output{logger: logger}
	if len(attributes) == 0 || string(attributes) == "null" {
		return output, nil
	}
	created, err := sink.New(attributes, logger)
	if err != nil {
		return nil, err
	}
	output.sink = created
	return output, nil
}

// Sink is the sink of the output, nil when there is none.
func (o *Output) Sink() sink.Sink {
	return o.sink
}

// Start starts the sink.
func (o *Output) Start() error {
	if o.sink == nil {
		return nil
	}
	return o.sink.Start()
}

// Stop stops the sink.
func (o *Output) Stop(ctx context.Context) {
	if o.sink == nil {
		return
	}
	if err := o.sink.Stop(ctx); err != nil {
		o.logger.Warn("the sink did not stop cleanly", "error", err.Error())
	}
}

// Deliver writes the body of an answer to the sink. An answer without a body
// has nothing for the sink. It is the Deliver of a Buffer.
func (o *Output) Deliver(ctx context.Context, ev *core.Event, response *core.Response) {
	if o.sink == nil || len(response.Body) == 0 {
		return
	}
	metadata := map[string]any{"timestamp": ev.Timestamp}
	for name, value := range ev.Fields {
		metadata[name] = value
	}
	if err := o.sink.Write(ctx, response.Body, metadata); err != nil && ctx.Err() == nil {
		o.failures.log(o.logger, slog.LevelWarn, "an answer could not be written to the sink", "error", err.Error())
	}
}

// RedactURL returns a URL without the password it may carry, for logs,
// telemetry and events: the address of a camera often holds one.
func RedactURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "(invalid URL)"
	}
	return parsed.Redacted()
}
