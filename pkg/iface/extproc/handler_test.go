/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/

package extproc

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
)

// fakePipeline answers every event as invoke says and keeps the last one.
type fakePipeline struct {
	invoke func(ctx context.Context, ev *core.Event) (*core.Response, error)
	last   *core.Event
	call   pipeline.Call
}

func (p *fakePipeline) Invoke(ctx context.Context, call pipeline.Call, ev *core.Event) (*core.Response, error) {
	p.last, p.call = ev, call
	return p.invoke(ctx, ev)
}

func (p *fakePipeline) TryInvoke(ctx context.Context, call pipeline.Call, ev *core.Event) (*core.Response, error) {
	return p.Invoke(ctx, call, ev)
}

func (p *fakePipeline) Stream(ctx context.Context, _ pipeline.Call, fn func(context.Context) (int, error)) error {
	_, err := fn(ctx)
	return err
}

func modified(context.Context, *core.Event) (*core.Response, error) {
	return &core.Response{StatusCode: 200, Body: []byte("modified")}, nil
}

func newTestInterface(t *testing.T, invoke func(context.Context, *core.Event) (*core.Response, error)) (*Interface, *fakePipeline) {
	configuration, err := NewConfiguration(func(target any) error {
		return json.Unmarshal([]byte(`{"kind": "extproc", "name": "guard", "type": "preprocessor", "port": 5051}`), target)
	})
	require.NoError(t, err)
	fake := &fakePipeline{invoke: invoke}
	ep, err := New(Options{Configuration: configuration, Pipeline: fake})
	require.NoError(t, err)
	return ep, fake
}

// newHandleTestContext is a request context as the server builds it: headers are
// always parsed from Envoy's, so AllHeaders is never nil.
func newHandleTestContext() *RequestContext {
	return &RequestContext{
		Method: "POST", Path: "/v1/chat", FullPath: "/v1/chat?user=a&tag=x&tag=y",
		Query:   map[string][]string{"user": {"a"}, "tag": {"x", "y"}},
		Started: time.Unix(1700000000, 0),
		AllHeaders: &AllHeaders{
			Headers:    map[string]string{"content-type": "text/plain", ProcessingPhaseHeader: "2", "x-both": "text"},
			RawHeaders: map[string][]byte{"x-raw": []byte("bytes"), "x-both": []byte("raw")},
		},
	}
}

func TestHandleEventReturnsFunctionResponse(t *testing.T) {
	ep, _ := newTestInterface(t, modified)
	response, err := ep.HandleEvent(newHandleTestContext(), []byte("original"))
	require.NoError(t, err)
	require.Equal(t, "modified", string(response.Body))
	// 200 is "no status set": the phase decides what to do with the answer
	require.Zero(t, response.Status)
}

func TestHandleEventBuildsTheEventFromTheExchange(t *testing.T) {
	ep, fake := newTestInterface(t, modified)
	_, err := ep.HandleEvent(newHandleTestContext(), []byte("original"))
	require.NoError(t, err)
	ev := fake.last
	require.Equal(t, "extproc", ev.Interface)
	require.Equal(t, "guard", ev.Name)
	require.Equal(t, "POST", ev.Method)
	require.Equal(t, "/v1/chat", ev.Path)
	require.Equal(t, "text/plain", ev.ContentType)
	require.Equal(t, "original", string(ev.Body))
	require.Equal(t, map[string]any{"user": "a", "tag": "x,y"}, ev.Fields)
	require.Equal(t, "bytes", ev.Headers["x-raw"])
	require.Equal(t, "raw", ev.Headers["x-both"], "a raw value overrides the string one")
	require.Equal(t, "2", ev.Headers[ProcessingPhaseHeader])
	require.Equal(t, time.Unix(1700000000, 0), ev.Timestamp)
	require.Equal(t, "extproc phase 2", fake.call.Operation)
}

func TestHandleEventTakesTheStatusFromTheProcessingHeader(t *testing.T) {
	ep, _ := newTestInterface(t, func(context.Context, *core.Event) (*core.Response, error) {
		return &core.Response{StatusCode: 200, Body: []byte("blocked"),
			Headers: map[string]string{"X-Processing-Status": "403", "X-Reason": "policy"}}, nil
	})
	response, err := ep.HandleEvent(newHandleTestContext(), nil)
	require.NoError(t, err)
	require.EqualValues(t, 403, response.Status)
	require.Equal(t, "policy", response.Headers["X-Reason"].Value)
	require.Equal(t, []byte("policy"), response.Headers["X-Reason"].RawValue)
	require.NotContains(t, response.Headers, "X-Processing-Status")
}

func TestHandleEventKeepsAnErrorStatusOfTheFunction(t *testing.T) {
	ep, _ := newTestInterface(t, func(context.Context, *core.Event) (*core.Response, error) {
		return &core.Response{StatusCode: 500, Body: []byte("Exception caught in handler")}, nil
	})
	response, err := ep.HandleEvent(newHandleTestContext(), nil)
	require.NoError(t, err)
	require.EqualValues(t, 500, response.Status)
}

// A failed call used to be returned as (nil, nil), so the request continued
// unmodified as if the function had succeeded.
func TestHandleEventReportsAFailedCall(t *testing.T) {
	for _, failure := range []error{errors.New("call failed"), core.ErrBusy, core.ErrTimeout, core.ErrUpstream} {
		ep, _ := newTestInterface(t, func(context.Context, *core.Event) (*core.Response, error) { return nil, failure })
		require.NotPanics(t, func() {
			response, err := ep.HandleEvent(newHandleTestContext(), []byte("original"))
			require.ErrorIs(t, err, failure)
			require.Nil(t, response)
		})
	}
}

// The stream of the exchange is the context of the call: when Envoy closes
// it, the work done for it is cancelled.
func TestHandleEventRunsInTheContextOfTheStream(t *testing.T) {
	ep, _ := newTestInterface(t, func(ctx context.Context, _ *core.Event) (*core.Response, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	stream, closeStream := context.WithCancel(context.Background())
	requestContext := newHandleTestContext()
	requestContext.Context = stream
	go func() {
		time.Sleep(50 * time.Millisecond)
		closeStream()
	}()
	begin := time.Now()
	_, err := ep.HandleEvent(requestContext, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, time.Since(begin), 2*time.Second)
}

func TestConfiguration(t *testing.T) {
	decode := func(text string) func(any) error {
		return func(target any) error { return json.Unmarshal([]byte(text), target) }
	}
	configuration, err := NewConfiguration(decode(`{"kind": "extproc", "type": "wrapprocessor", "port": 5051,
		"gracefulShutdownTimeout": 3, "maxConcurrentStreams": 7}`))
	require.NoError(t, err)
	require.Equal(t, OperatorTypeWrap, configuration.Type)
	require.Equal(t, "extproc", configuration.Name)
	require.Equal(t, 3, configuration.GracefulShutdownTimeout)
	require.EqualValues(t, 7, configuration.MaxConcurrentStreams)
	require.Equal(t, NewDefaultOptions(), configuration.ProcessingOptions)

	// options that are given replace the defaults as a whole
	configuration, err = NewConfiguration(decode(`{"type": "preprocessor", "port": 1, "processingOptions": {"logStream": true}}`))
	require.NoError(t, err)
	require.True(t, configuration.ProcessingOptions.LogStream)
	require.False(t, configuration.ProcessingOptions.DecompressBodies)

	for _, invalid := range []string{`{"port": 5051}`, `{"type": "preprocessor"}`, `{"type": "nothing", "port": 1}`} {
		_, err := NewConfiguration(decode(invalid))
		require.Error(t, err, invalid)
	}
}

func TestInterfaceStartsAndStops(t *testing.T) {
	ep, _ := newTestInterface(t, modified)
	ep.configuration.Port = 0 // a free port
	require.NoError(t, ep.Start())
	require.NotEmpty(t, ep.Addr())
	require.NoError(t, ep.Shutdown(context.Background()))
}
