/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/

// Package openinference implements the Open Inference Protocol v2 interface,
// over REST and gRPC. An inference request becomes one event for the workload,
// in the JSON form of the protocol, and the answer of the workload becomes the
// inference response. A workload that takes typed tensors is called with
// them directly, without the JSON form.
package openinference

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"google.golang.org/grpc"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/serving"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
	pb "github.com/scc-digitalhub/digitalhub-serverless/pkg/proto/inference/v2"
)

// Kind is the kind of the interface.
const Kind = "openinference"

// Options configure the interface.
type Options struct {
	Configuration *Configuration
	// Workload is asked for what it knows about its model, and for typed
	// inference when it offers it; calls go through Pipeline.
	Workload core.Workload
	Pipeline pipeline.Pipeline
	// Platform is what the model metadata reports as the platform: the kind
	// of the workload.
	Platform string
	Logger   *slog.Logger
	// MeterProvider defaults to the global one.
	MeterProvider metric.MeterProvider
}

// Server is a running openinference interface.
type Server = openInference

type openInference struct {
	configuration *Configuration
	logger        *slog.Logger
	workload      core.Workload
	pipeline      pipeline.Pipeline
	platform      string
	metrics       *serving.HTTPMetrics
	grpcOptions   []grpc.ServerOption // the metrics of the gRPC calls

	// Server instances
	restServer   *http.Server
	grpcServer   *grpc.Server
	restListener net.Listener
	grpcListener net.Listener

	// Context and synchronization
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// defaultShutdownTimeout bounds how long Shutdown lets in-flight requests
// finish when its context has no deadline: a client holding a connection or
// stream open must not keep the gateway from terminating.
const defaultShutdownTimeout = 5 * time.Second

// forcedCloseGrace bounds the wait for the servers to return once their
// connections have been closed.
const forcedCloseGrace = time.Second

// New returns an interface that is not listening yet.
func New(opts Options) (*Server, error) {
	if opts.Configuration == nil || opts.Pipeline == nil {
		return nil, fmt.Errorf("openinference interface: a configuration and a pipeline are required")
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	metrics, err := serving.NewHTTPMetrics(opts.MeterProvider)
	if err != nil {
		return nil, err
	}
	grpcOptions, err := serving.GRPCMetrics(opts.MeterProvider, &pb.GRPCInferenceService_ServiceDesc)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	oi := &openInference{
		metrics:       metrics,
		grpcOptions:   grpcOptions,
		configuration: opts.Configuration,
		logger:        opts.Logger,
		workload:      opts.Workload,
		pipeline:      opts.Pipeline,
		platform:      opts.Platform,
		ctx:           ctx,
		cancel:        cancel,
	}
	return oi, nil
}

// Start opens the ports and serves in the background.
func (oi *openInference) Start() error {
	// Both listeners are opened before anything is served, so that a port that
	// is taken fails the start instead of a goroutine later.
	if oi.configuration.EnableREST {
		listener, err := net.Listen("tcp", fmt.Sprintf(":%d", oi.configuration.RESTPort))
		if err != nil {
			return fmt.Errorf("openinference interface %q: REST: %w", oi.configuration.Name, err)
		}
		oi.restListener = listener
		oi.restServer = oi.newRESTServer()
	}
	if oi.configuration.EnableGRPC {
		listener, err := net.Listen("tcp", fmt.Sprintf(":%d", oi.configuration.GRPCPort))
		if err != nil {
			if oi.restListener != nil {
				oi.restListener.Close()
			}
			return fmt.Errorf("openinference interface %q: gRPC: %w", oi.configuration.Name, err)
		}
		oi.grpcListener = listener
		oi.grpcServer = oi.newGRPCServer()
	}

	if oi.restServer != nil {
		oi.wg.Add(1)
		go func() {
			defer oi.wg.Done()
			if err := oi.restServer.Serve(oi.restListener); err != nil && err != http.ErrServerClosed {
				oi.logger.Error("REST server failed", "error", err)
			}
		}()
	}
	if oi.grpcServer != nil {
		oi.wg.Add(1)
		go func() {
			defer oi.wg.Done()
			// ErrServerStopped: Stop ran before serving started, as ErrServerClosed for REST
			if err := oi.grpcServer.Serve(oi.grpcListener); err != nil && err != grpc.ErrServerStopped {
				oi.logger.Error("gRPC server failed", "error", err)
			}
		}()
	}
	return nil
}

// RESTAddr and GRPCAddr are the addresses the interface listens on, once
// started; empty for a protocol that is not enabled.
func (oi *openInference) RESTAddr() string {
	if oi.restListener == nil {
		return ""
	}
	return oi.restListener.Addr().String()
}

func (oi *openInference) GRPCAddr() string {
	if oi.grpcListener == nil {
		return ""
	}
	return oi.grpcListener.Addr().String()
}

// Shutdown stops accepting requests and lets those in flight finish until ctx
// is done (for defaultShutdownTimeout when ctx has no deadline); then it closes
// what is left.
func (oi *openInference) Shutdown(ctx context.Context) error {
	oi.cancel()

	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultShutdownTimeout)
		defer cancel()
	}

	// REST and gRPC stop together, so that one slow to stop does not use up
	// the time of the other
	var stopping sync.WaitGroup
	if oi.restServer != nil {
		stopping.Add(1)
		go func() {
			defer stopping.Done()
			if err := oi.restServer.Shutdown(ctx); err != nil {
				oi.logger.Warn("REST server did not shut down in time, closing its connections",
					"error", err)
				oi.restServer.Close() // nolint: errcheck
			}
		}()
	}

	if oi.grpcServer != nil {
		stopping.Add(1)
		go func() {
			defer stopping.Done()
			stopped := make(chan struct{})
			go func() {
				oi.grpcServer.GracefulStop()
				close(stopped)
			}()
			select {
			case <-stopped:
			case <-ctx.Done():
				oi.logger.Warn("gRPC server did not shut down in time, closing its connections")
				// Stop closes listeners and connections at once, but returns only when
				// every handler has: one blocked in a function call would block it, so
				// it is not waited for
				go oi.grpcServer.Stop()
			}
		}()
	}
	stopping.Wait()

	// Wait for the serving goroutines. grpc's Serve, like Stop, returns only once
	// its handlers have, so after a forced close this wait is bounded too.
	served := make(chan struct{})
	go func() {
		oi.wg.Wait()
		close(served)
	}()
	select {
	case <-served:
	case <-time.After(forcedCloseGrace):
		oi.logger.Warn("Requests still in progress after closing the servers; not waiting for them")
	}
	return nil
}

func (oi *openInference) newRESTServer() *http.Server {
	mux := http.NewServeMux()
	oi.registerRESTHandlers(mux)

	return &http.Server{
		Handler: oi.metrics.Handler(mux, func(r *http.Request) string {
			template, _, _ := route(r.URL.EscapedPath())
			return template
		}),
		// Guard against slow-header clients holding sockets open; body reads are
		// bounded per-handler with http.MaxBytesReader instead (big tensors are fine).
		ReadHeaderTimeout: 10 * time.Second,
	}
}

func (oi *openInference) newGRPCServer() *grpc.Server {
	// Raise the receive limit well above the 4MB grpc-go default: v2 inference
	// tensors easily exceed it (a single 1x3x640x640 FP32 input is ~4.9MB); 512MB
	// matches the rust serve backend. Send is left at the grpc-go default (~2GB).
	server := grpc.NewServer(append([]grpc.ServerOption{grpc.MaxRecvMsgSize(512 * 1024 * 1024)}, oi.grpcOptions...)...)
	oi.registerGRPCHandlers(server)
	return server
}

// infer sends an inference request, in the JSON form of the protocol, to the
// workload as one event and returns its answer.
func (oi *openInference) infer(ctx context.Context, call pipeline.Call,
	headers map[string]string, body []byte, parameters map[string]any) (*core.Response, error) {
	headers["X-Model-Name"] = oi.configuration.ModelName
	headers["X-Model-Version"] = oi.configuration.ModelVersion
	for _, name := range traceHeaders {
		if value := call.Carrier.Get(name); value != "" {
			headers[name] = value
		}
	}
	event := &core.Event{
		ID:          core.NewEventID(),
		Interface:   Kind,
		Name:        oi.configuration.Name,
		Method:      http.MethodPost,
		Path:        "/v2/models/" + oi.configuration.ModelName + "/infer",
		Headers:     headers,
		Fields:      parameters,
		ContentType: "application/json",
		Body:        body,
		Timestamp:   time.Now(),
	}
	return oi.pipeline.Invoke(ctx, call, event)
}

// restCall describes a REST inference for telemetry, named by the route of the
// protocol as it is in the metrics.
func (oi *openInference) restCall(r *http.Request) pipeline.Call {
	template, _, _ := route(r.URL.EscapedPath())
	call := oi.call(serving.Operation(r.Method, template), propagation.HeaderCarrier(r.Header))
	if template != "" {
		call.Attributes = append(call.Attributes, attribute.String(serving.AttrRoute, template))
	}
	return call
}

// call describes an inference call for telemetry.
func (oi *openInference) call(operation string, carrier propagation.TextMapCarrier) pipeline.Call {
	return pipeline.Call{
		Interface: Kind,
		Name:      oi.configuration.Name,
		Operation: operation,
		Attributes: []attribute.KeyValue{
			attribute.String("dh.model.name", oi.configuration.ModelName),
			attribute.String("dh.model.version", oi.configuration.ModelVersion),
		},
		Carrier: carrier,
	}
}
