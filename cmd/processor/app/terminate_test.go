/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/

package app

import (
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/nuclio/nuclio/pkg/functionconfig"
	"github.com/nuclio/nuclio/pkg/processor/trigger"
	nucliozap "github.com/nuclio/zap"
	"github.com/stretchr/testify/require"
)

// stoppingTrigger is a trigger whose Stop blocks until release is closed.
type stoppingTrigger struct {
	trigger.Trigger
	release    chan struct{}
	terminated atomic.Bool
	stopped    atomic.Bool
}

func (s *stoppingTrigger) SignalWorkersToTerminate() error {
	s.terminated.Store(true)
	return nil
}

func (s *stoppingTrigger) Stop(bool) (functionconfig.Checkpoint, error) {
	if s.release != nil {
		<-s.release
	}
	s.stopped.Store(true)
	return nil, nil
}

func (s *stoppingTrigger) GetKind() string { return "test" }
func (s *stoppingTrigger) GetName() string { return "test" }

func TestTerminateAllTriggersDoesNotWaitForeverOnStop(t *testing.T) {
	defer func(timeout time.Duration) { triggerStopTimeout = timeout }(triggerStopTimeout)
	triggerStopTimeout = 200 * time.Millisecond

	log, err := nucliozap.NewNuclioZapTest("processor")
	require.NoError(t, err)

	stuck := &stoppingTrigger{release: make(chan struct{})}
	defer close(stuck.release)
	healthy := &stoppingTrigger{}
	p := &Processor{logger: log, triggers: []trigger.Trigger{stuck, healthy}}

	returned := make(chan struct{})
	go func() {
		p.terminateAllTriggers(syscall.SIGTERM)
		close(returned)
	}()

	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("terminateAllTriggers is still waiting on a trigger that does not stop")
	}
	require.True(t, stuck.terminated.Load() && healthy.terminated.Load(), "workers of every trigger are terminated")
	require.True(t, healthy.stopped.Load(), "a trigger that stops is stopped")
	require.False(t, stuck.stopped.Load())
}
