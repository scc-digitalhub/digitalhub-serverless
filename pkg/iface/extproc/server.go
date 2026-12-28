/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/
package extproc

import (
	"context"
	"errors"
	"net"
	"strconv"
	"time"

	epb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/grpc"
	hpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/serving"
)

// Supported gRPC service options in the Serve* helpers.
type ExtProcServerOptions struct {
	GracefulShutdownTimeout int
	MaxConcurrentStreams    uint32
	// MeterProvider defaults to the global one.
	MeterProvider metric.MeterProvider
}

// Default gRPC service options in the Serve* helpers.
func DefaultServerOptions() ExtProcServerOptions {
	return ExtProcServerOptions{
		GracefulShutdownTimeout: 15,
		MaxConcurrentStreams:    100,
	}
}

// Server runs the gRPC ExternalProcessor service for a RequestProcessor, with
// the standard gRPC health service and reflection.
type Server struct {
	options  ExtProcServerOptions
	name     string
	listener net.Listener
	server   *grpc.Server
}

// NewServer returns a server that is not listening yet.
func NewServer(serverOpts ExtProcServerOptions, processor RequestProcessor) (*Server, error) {
	if processor == nil {
		return nil, errors.New("cannot process request streams without a processor")
	}
	options, err := serving.GRPCMetrics(serverOpts.MeterProvider, &epb.ExternalProcessor_ServiceDesc)
	if err != nil {
		return nil, err
	}
	server := grpc.NewServer(append(options, grpc.MaxConcurrentStreams(serverOpts.MaxConcurrentStreams))...)
	reflection.Register(server)
	name := processor.GetName()
	epb.RegisterExternalProcessorServer(server, &GenericExtProcServer{
		name:      name,
		processor: processor,
		options:   processor.GetOptions(),
	})
	hpb.RegisterHealthServer(server, &HealthServer{})
	return &Server{options: serverOpts, name: name, server: server}, nil
}

// Start opens the port and serves in the background.
func (s *Server) Start(port int) error {
	listener, err := net.Listen("tcp", ":"+strconv.Itoa(port))
	if err != nil {
		return err
	}
	s.listener = listener
	go s.server.Serve(listener) // nolint: errcheck
	return nil
}

// Addr is the address the server listens on, once started.
func (s *Server) Addr() string {
	if s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

// Shutdown stops accepting streams and lets the open ones finish until ctx is
// done, and for at most the graceful shutdown timeout; then it closes them.
func (s *Server) Shutdown(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(s.options.GracefulShutdownTimeout)*time.Second)
	defer cancel()
	stopped := make(chan struct{})
	go func() {
		s.server.GracefulStop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-ctx.Done():
		// Stop returns only when every handler has: one waiting for the
		// workload would block it, so it is not waited for
		go s.server.Stop()
	}
}
