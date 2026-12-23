// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package pipelinetest has a stand-in for the pipeline, for the tests of the
// interfaces.
package pipelinetest

import (
	"context"
	"errors"
	"sync"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
)

// Func is a pipeline made of a function: every call of the event path is
// answered by it, in place of a workload.
type Func func(ctx context.Context, call pipeline.Call, ev *core.Event) (*core.Response, error)

var _ pipeline.Pipeline = Func(nil)

// Invoke implements pipeline.Pipeline.
func (f Func) Invoke(ctx context.Context, call pipeline.Call, ev *core.Event) (*core.Response, error) {
	return f(ctx, call, ev)
}

// TryInvoke implements pipeline.Pipeline.
func (f Func) TryInvoke(ctx context.Context, call pipeline.Call, ev *core.Event) (*core.Response, error) {
	return f(ctx, call, ev)
}

// Stream implements pipeline.Pipeline; a Func has no stream path.
func (f Func) Stream(context.Context, pipeline.Call, func(context.Context) (int, error)) error {
	return errors.New("pipelinetest: no stream path")
}

// Recorder keeps the events and calls it is given and answers them with
// Answer, or with status 200 and the body of the event when Answer is nil.
type Recorder struct {
	Answer func(ctx context.Context, ev *core.Event) (*core.Response, error)

	mu     sync.Mutex
	events []*core.Event
	calls  []pipeline.Call
}

// Pipeline is the recorder as a pipeline.
func (r *Recorder) Pipeline() pipeline.Pipeline {
	return Func(func(ctx context.Context, call pipeline.Call, ev *core.Event) (*core.Response, error) {
		r.mu.Lock()
		r.events = append(r.events, ev)
		r.calls = append(r.calls, call)
		r.mu.Unlock()
		if r.Answer == nil {
			return &core.Response{StatusCode: 200, Body: ev.Body}, nil
		}
		return r.Answer(ctx, ev)
	})
}

// Events returns the events received so far.
func (r *Recorder) Events() []*core.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*core.Event(nil), r.events...)
}

// Calls returns the calls received so far.
func (r *Recorder) Calls() []pipeline.Call {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]pipeline.Call(nil), r.calls...)
}
