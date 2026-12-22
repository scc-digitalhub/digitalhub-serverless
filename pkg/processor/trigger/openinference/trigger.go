/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/

package openinference

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/nuclio/errors"
	"github.com/nuclio/logger"
	"github.com/nuclio/nuclio/pkg/common"
	"github.com/nuclio/nuclio/pkg/functionconfig"
	"github.com/nuclio/nuclio/pkg/processor/trigger"
	"github.com/nuclio/nuclio/pkg/processor/worker"
	"google.golang.org/grpc"
)

type openInference struct {
	trigger.AbstractTrigger
	configuration *Configuration

	// Server instances
	restServer *http.Server
	grpcServer *grpc.Server

	// Context and synchronization
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// shutdownTimeout bounds the graceful phase of Stop (defaultShutdownTimeout when 0)
	shutdownTimeout time.Duration
}

// defaultShutdownTimeout bounds how long Stop lets in-flight requests finish
// before closing the remaining connections: a client holding a connection or
// stream open must not keep the processor from terminating.
const defaultShutdownTimeout = 5 * time.Second

// forcedCloseGrace bounds the wait for the servers to return once their
// connections have been closed.
const forcedCloseGrace = time.Second

func newTrigger(
	logger logger.Logger,
	workerAllocator worker.Allocator,
	configuration *Configuration,
	restartTriggerChan chan trigger.Trigger,
) (trigger.Trigger, error) {

	abstract, err := trigger.NewAbstractTrigger(
		logger,
		workerAllocator,
		&configuration.Configuration,
		"sync",
		"openinference",
		configuration.Name,
		restartTriggerChan,
	)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to create abstract trigger")
	}

	ctx, cancel := context.WithCancel(context.Background())

	newTrigger := &openInference{
		AbstractTrigger: abstract,
		configuration:   configuration,
		ctx:             ctx,
		cancel:          cancel,
	}
	newTrigger.Trigger = newTrigger

	logger.InfoWith("OpenInference trigger created",
		"modelName", configuration.ModelName,
		"modelVersion", configuration.ModelVersion,
		"enableREST", configuration.EnableREST,
		"enableGRPC", configuration.EnableGRPC,
		"restPort", configuration.RESTPort,
		"grpcPort", configuration.GRPCPort)

	return newTrigger, nil
}

func (oi *openInference) Start(checkpoint functionconfig.Checkpoint) error {
	oi.Logger.InfoWith("Starting OpenInference trigger",
		"modelName", oi.configuration.ModelName,
		"modelVersion", oi.configuration.ModelVersion)

	// The servers are created here, before their goroutines start, so that Stop
	// always sees them: a server created by its goroutine could be missed by an
	// early Stop, which would then wait forever for it to finish serving.

	// Start REST server if enabled
	if oi.configuration.EnableREST {
		oi.restServer = oi.newRESTServer()
		oi.wg.Add(1)
		go func() {
			defer oi.wg.Done()
			if err := oi.serveREST(); err != nil {
				oi.Logger.ErrorWith("REST server failed", "error", err)
			}
		}()
	}

	// Start gRPC server if enabled
	if oi.configuration.EnableGRPC {
		oi.grpcServer = oi.newGRPCServer()
		oi.wg.Add(1)
		go func() {
			defer oi.wg.Done()
			if err := oi.serveGRPC(); err != nil {
				oi.Logger.ErrorWith("gRPC server failed", "error", err)
			}
		}()
	}

	oi.Logger.InfoWith("OpenInference trigger started successfully")
	return nil
}

func (oi *openInference) Stop(force bool) (functionconfig.Checkpoint, error) {
	oi.Logger.InfoWith("Stopping OpenInference trigger")

	// Cancel context to signal shutdown
	if oi.cancel != nil {
		oi.cancel()
	}

	// Let in-flight requests finish, for at most the shutdown timeout in total
	timeout := oi.shutdownTimeout
	if timeout <= 0 {
		timeout = defaultShutdownTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// Stop REST server
	if oi.restServer != nil {
		if err := oi.restServer.Shutdown(ctx); err != nil {
			oi.Logger.WarnWith("REST server did not shut down in time, closing its connections",
				"timeout", timeout.String(), "error", err)
			oi.restServer.Close() // nolint: errcheck
		}
	}

	// Stop gRPC server
	if oi.grpcServer != nil {
		stopped := make(chan struct{})
		go func() {
			oi.grpcServer.GracefulStop()
			close(stopped)
		}()
		select {
		case <-stopped:
		case <-ctx.Done():
			oi.Logger.WarnWith("gRPC server did not shut down in time, closing its connections",
				"timeout", timeout.String())
			// Stop closes listeners and connections at once, but returns only when
			// every handler has: one blocked in a function call would block it, so
			// it is not waited for
			go oi.grpcServer.Stop()
		}
	}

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
		oi.Logger.WarnWith("Requests still in progress after closing the servers; not waiting for them")
	}

	oi.Logger.InfoWith("OpenInference trigger stopped")
	return nil, nil
}

func (oi *openInference) GetConfig() map[string]interface{} {
	return common.StructureToMap(oi.configuration)
}

func (oi *openInference) newRESTServer() *http.Server {
	mux := http.NewServeMux()
	oi.registerRESTHandlers(mux)

	return &http.Server{
		Addr:    fmt.Sprintf(":%d", oi.configuration.RESTPort),
		Handler: mux,
		// Guard against slow-header clients holding sockets open; body reads are
		// bounded per-handler with http.MaxBytesReader instead (big tensors are fine).
		ReadHeaderTimeout: 10 * time.Second,
	}
}

func (oi *openInference) serveREST() error {
	oi.Logger.InfoWith("Starting REST server", "address", oi.restServer.Addr)

	if err := oi.restServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return errors.Wrap(err, "REST server failed")
	}

	return nil
}

func (oi *openInference) newGRPCServer() *grpc.Server {
	// Raise the receive limit well above the 4MB grpc-go default: v2 inference
	// tensors easily exceed it (a single 1x3x640x640 FP32 input is ~4.9MB); 512MB
	// matches the rust serve backend. Send is left at the grpc-go default (~2GB).
	server := grpc.NewServer(
		grpc.MaxRecvMsgSize(512 * 1024 * 1024),
	)
	oi.registerGRPCHandlers(server)
	return server
}

func (oi *openInference) serveGRPC() error {
	addr := fmt.Sprintf(":%d", oi.configuration.GRPCPort)

	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return errors.Wrap(err, "Failed to create gRPC listener")
	}

	oi.Logger.InfoWith("Starting gRPC server", "address", addr)

	// ErrServerStopped: Stop ran before serving started, as ErrServerClosed for REST
	if err := oi.grpcServer.Serve(listener); err != nil && err != grpc.ErrServerStopped {
		return errors.Wrap(err, "gRPC server failed")
	}

	return nil
}
