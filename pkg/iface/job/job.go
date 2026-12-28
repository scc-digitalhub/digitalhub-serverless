// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package job implements the job interface: the workload is run to
// completion and its exit code is the result. There is no listener and no
// event.
package job

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/supervisor"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/workload/command"
)

// InputEnvVar names the file that holds the input of the job.
const InputEnvVar = "DH_JOB_INPUT"

// The trace context of a process, in the W3C format of the HTTP headers. The
// gateway reads its parent from them and gives the workload its own span.
const (
	traceparentEnvVar = "TRACEPARENT"
	tracestateEnvVar  = "TRACESTATE"
)

// Options describe a job.
type Options struct {
	// Name is the name of the interface.
	Name string
	// Argv, Env and Dir are the process to run.
	Argv []string
	Env  []string
	Dir  string
	// Timeout stops the job; zero means none.
	Timeout time.Duration
	// Input is made available to the workload in the file named by
	// DH_JOB_INPUT; nil for none. InputFile names an existing file instead.
	Input     []byte
	InputFile string
	Logger    *slog.Logger
}

// Run runs the job and returns the exit code of the gateway.
func Run(ctx context.Context, opts Options) int {
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	env := supervisor.SetEnv(opts.Env, "DH_INTERFACE_NAME", opts.Name)
	switch {
	case opts.InputFile != "":
		env = supervisor.SetEnv(env, InputEnvVar, opts.InputFile)
	case opts.Input != nil:
		file, err := os.CreateTemp("", "dh-job-input-")
		if err == nil {
			_, err = file.Write(opts.Input)
			file.Close()
			defer os.Remove(file.Name())
		}
		if err != nil {
			logger.Error("the input of the job could not be written", "error", err.Error())
			return core.ExitStart
		}
		env = supervisor.SetEnv(env, InputEnvVar, file.Name())
	}

	begin := time.Now()
	// who started the job may have put it in a trace of its own
	parent := propagation.TraceContext{}.Extract(ctx, propagation.MapCarrier{
		"traceparent": supervisor.GetEnv(env, traceparentEnvVar), "tracestate": supervisor.GetEnv(env, tracestateEnvVar),
	})
	spanCtx, span := otel.Tracer(pipeline.ScopeName).Start(parent, "job",
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(attribute.String("dh.interface", "job"), attribute.String("dh.interface.name", opts.Name)))
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(spanCtx, carrier)
	if traceparent := carrier.Get("traceparent"); traceparent != "" {
		env = supervisor.SetEnv(env, traceparentEnvVar, traceparent)
		// the state belongs to the parent: one that came with a parent that
		// could not be read is not given to the workload next to another
		if state := carrier.Get("tracestate"); state != supervisor.GetEnv(env, tracestateEnvVar) {
			env = supervisor.SetEnv(env, tracestateEnvVar, state)
		}
	}

	runner := &command.Runner{Argv: opts.Argv, Env: env, Dir: opts.Dir, Timeout: opts.Timeout, Logger: logger}
	exitCode, err := runner.Run(ctx)
	elapsed := time.Since(begin)

	span.SetAttributes(attribute.Int("process.exit.code", exitCode))
	switch {
	case err != nil:
		span.SetStatus(codes.Error, err.Error())
	case exitCode != 0:
		span.SetStatus(codes.Error, fmt.Sprintf("exit code %d", exitCode))
	}
	span.End()
	if duration, metricErr := otel.Meter(pipeline.ScopeName).Float64Histogram("dh.job.duration",
		metric.WithUnit("s"), metric.WithDescription("Duration of a job, by exit code")); metricErr == nil {
		duration.Record(ctx, elapsed.Seconds(), metric.WithAttributes(attribute.Int("process.exit.code", exitCode)))
	}

	attributes := []any{"exit_code", exitCode, "duration_ms", float64(elapsed.Microseconds()) / 1000}
	switch {
	case err != nil:
		logger.Error("job could not be run", append(attributes, "error", err.Error())...)
	case exitCode == core.ExitTimeout && opts.Timeout > 0 && elapsed >= opts.Timeout:
		logger.Error("job stopped: it ran longer than its timeout", append(attributes, "timeout", opts.Timeout.String())...)
	case exitCode != 0:
		logger.Error("job failed", attributes...)
	default:
		logger.Info("job completed", attributes...)
	}
	return exitCode
}
