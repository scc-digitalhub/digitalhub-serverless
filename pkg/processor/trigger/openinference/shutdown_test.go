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
	goruntime "runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nuclio/logger"
	nuclio "github.com/nuclio/nuclio-sdk-go"
	"github.com/nuclio/nuclio/pkg/processor/runtime"
	"github.com/nuclio/nuclio/pkg/processor/worker"
	pb "github.com/scc-digitalhub/digitalhub-serverless/pkg/proto/inference/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// blockingRuntime holds every event until release is closed.
type blockingRuntime struct {
	runtime.Runtime
	release  chan struct{}
	inFlight atomic.Int32
}

func (r *blockingRuntime) ProcessEvent(nuclio.Event, logger.Logger) (interface{}, error) {
	r.inFlight.Add(1)
	<-r.release
	return nuclio.Response{StatusCode: http.StatusOK, Body: []byte(`{"outputs":[]}`)}, nil
}

func freeTestPort(t *testing.T) int {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

func startTestServers(t *testing.T, r runtime.Runtime) *openInference {
	oi := createTestOpenInferenceTrigger(t)
	oi.configuration.RESTPort = freeTestPort(t)
	oi.configuration.GRPCPort = freeTestPort(t)
	for oi.configuration.GRPCPort == oi.configuration.RESTPort {
		oi.configuration.GRPCPort = freeTestPort(t)
	}
	// a pool, as in production: each worker handles one event at a time
	var workers []*worker.Worker
	for i := 0; i < 2; i++ {
		w, err := worker.NewWorker(oi.Logger, i, r)
		require.NoError(t, err)
		workers = append(workers, w)
	}
	var err error
	oi.WorkerAllocator, err = worker.NewFixedPoolWorkerAllocator(oi.Logger, workers)
	require.NoError(t, err)
	require.NoError(t, oi.Start(nil))
	return oi
}

// stopWithin runs Stop and fails the test if it takes longer than limit.
func stopWithin(t *testing.T, oi *openInference, limit time.Duration) time.Duration {
	start := time.Now()
	stopped := make(chan struct{})
	go func() {
		oi.Stop(false) // nolint: errcheck
		close(stopped)
	}()
	select {
	case <-stopped:
		return time.Since(start)
	case <-time.After(limit):
		stacks := make([]byte, 1<<20)
		n := goruntime.Stack(stacks, true)
		t.Fatalf("Stop still waiting after %s; goroutines:\n%s", limit, stacks[:n])
		return 0
	}
}

// A client whose request is in flight (REST) or whose stream is open (gRPC)
// used to keep Stop waiting for good, and the processor from terminating.
func TestStopDoesNotWaitForeverOnInFlightRequests(t *testing.T) {
	r := &blockingRuntime{release: make(chan struct{})}
	defer close(r.release)
	oi := startTestServers(t, r)
	oi.shutdownTimeout = 300 * time.Millisecond

	// an inference that never completes, on each protocol
	restURL := fmt.Sprintf("http://127.0.0.1:%d/v2/models/test-model/infer", oi.configuration.RESTPort)
	go func() {
		require.Eventually(t, func() bool {
			_, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/v2/health/live", oi.configuration.RESTPort))
			return err == nil
		}, 5*time.Second, 20*time.Millisecond)
		http.Post(restURL, "application/json", strings.NewReader( // nolint: errcheck
			`{"inputs":[{"name":"x","datatype":"FP32","shape":[1],"data":[1]}]}`))
	}()
	conn, err := grpc.NewClient(fmt.Sprintf("127.0.0.1:%d", oi.configuration.GRPCPort),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()
	go pb.NewGRPCInferenceServiceClient(conn).ModelInfer(context.Background(), &pb.ModelInferRequest{ // nolint: errcheck
		ModelName: "test-model",
		Inputs: []*pb.ModelInferRequest_InferInputTensor{{Name: "x", Datatype: "FP32", Shape: []int64{1},
			Contents: &pb.InferTensorContents{Fp32Contents: []float32{1}}}},
	})
	require.Eventually(t, func() bool { return r.inFlight.Load() == 2 }, 5*time.Second, 10*time.Millisecond,
		"both requests must be in flight before stopping")

	elapsed := stopWithin(t, oi, 5*time.Second)
	require.GreaterOrEqual(t, elapsed, oi.shutdownTimeout, "in-flight requests get the graceful period")
}

// Stop right after Start must find the servers: they used to be created by the
// goroutines serving them, so an early Stop could miss them and wait forever.
func TestStopRightAfterStart(t *testing.T) {
	r := &blockingRuntime{release: make(chan struct{})}
	defer close(r.release)
	oi := startTestServers(t, r)
	stopWithin(t, oi, 5*time.Second)

	_, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/v2/health/live", oi.configuration.RESTPort))
	require.Error(t, err, "the REST server must be stopped")
}
