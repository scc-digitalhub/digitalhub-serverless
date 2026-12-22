/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/

package extproc

import (
	"errors"
	"testing"
	"time"

	"github.com/nuclio/logger"
	nuclio "github.com/nuclio/nuclio-sdk-go"
	"github.com/nuclio/nuclio/pkg/functionconfig"
	"github.com/nuclio/nuclio/pkg/processor"
	"github.com/nuclio/nuclio/pkg/processor/runtime"
	"github.com/nuclio/nuclio/pkg/processor/trigger"
	"github.com/nuclio/nuclio/pkg/processor/worker"
	nucliozap "github.com/nuclio/zap"
	"github.com/stretchr/testify/require"
)

// fakeRuntime answers every event with err, or with a modified body.
type fakeRuntime struct {
	runtime.Runtime
	err error
}

func (r *fakeRuntime) ProcessEvent(nuclio.Event, logger.Logger) (interface{}, error) {
	if r.err != nil {
		return nil, r.err
	}
	return nuclio.Response{StatusCode: 200, Body: []byte("modified")}, nil
}

// failingAllocator fails every allocation.
type failingAllocator struct {
	worker.Allocator
}

func (a *failingAllocator) Allocate(time.Duration) (*worker.Worker, error) {
	return nil, errors.New("no worker")
}

func newHandleTestTrigger(t *testing.T, r runtime.Runtime) *extproc {
	log, err := nucliozap.NewNuclioZapTest("extproc")
	require.NoError(t, err)
	w, err := worker.NewWorker(log, 0, r)
	require.NoError(t, err)
	allocator, err := worker.NewSingletonWorkerAllocator(log, w)
	require.NoError(t, err)

	configuration := &Configuration{
		Configuration: trigger.Configuration{
			Trigger: &functionconfig.Trigger{Kind: "extproc", Name: "test"},
			RuntimeConfiguration: &runtime.Configuration{
				Configuration: &processor.Configuration{},
			},
		},
		Type: OperatorTypePre,
	}
	triggerInstance, err := newTrigger(log, allocator, configuration, nil)
	require.NoError(t, err)
	return triggerInstance.(*extproc)
}

// newHandleTestContext is a request context as the server builds it: headers are
// always parsed from Envoy's, so AllHeaders is never nil.
func newHandleTestContext() *RequestContext {
	return &RequestContext{AllHeaders: &AllHeaders{
		Headers:    map[string]string{"content-type": "text/plain"},
		RawHeaders: map[string][]byte{},
	}}
}

func TestHandleEventReturnsFunctionResponse(t *testing.T) {
	ep := newHandleTestTrigger(t, &fakeRuntime{})

	response, err := ep.HandleEvent(newHandleTestContext(), []byte("original"))
	require.NoError(t, err)
	require.Equal(t, "modified", string(response.Body))
}

// A function error used to be returned as (nil, nil), so the request continued
// unmodified as if the function had succeeded; and clearing the request's pool
// slot dereferenced the free (nil) slots, panicking the trigger.
func TestHandleEventReportsFunctionError(t *testing.T) {
	functionError := errors.New("function failed")
	ep := newHandleTestTrigger(t, &fakeRuntime{err: functionError})

	require.NotPanics(t, func() {
		response, err := ep.HandleEvent(newHandleTestContext(), []byte("original"))
		require.ErrorIs(t, err, functionError)
		require.Nil(t, response)
	})
}

func TestHandleEventReportsAllocationFailure(t *testing.T) {
	ep := newHandleTestTrigger(t, &fakeRuntime{})
	ep.WorkerAllocator = &failingAllocator{Allocator: ep.WorkerAllocator}

	require.NotPanics(t, func() {
		response, err := ep.HandleEvent(newHandleTestContext(), []byte("original"))
		require.ErrorContains(t, err, "Failed to allocate worker")
		require.Nil(t, response)
	})
}
