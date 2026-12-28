// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/serving"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
)

// fakePipeline answers with what invoke returns and keeps the last event.
type fakePipeline struct {
	invoke func(ev *core.Event) (*core.Response, error)
	last   *core.Event
	call   pipeline.Call
}

func (f *fakePipeline) Invoke(_ context.Context, call pipeline.Call, ev *core.Event) (*core.Response, error) {
	f.last, f.call = ev, call
	return f.invoke(ev)
}

func (f *fakePipeline) TryInvoke(ctx context.Context, call pipeline.Call, ev *core.Event) (*core.Response, error) {
	return f.Invoke(ctx, call, ev)
}

func (f *fakePipeline) Stream(context.Context, pipeline.Call, func(context.Context) (int, error)) error {
	return errors.New("not used")
}

func serve(t *testing.T, fake *fakePipeline, maxBodySize int64) string {
	t.Helper()
	server, err := New(Options{Name: "api", Address: "127.0.0.1:0", MaxBodySize: maxBodySize, Pipeline: fake})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Shutdown(context.Background()) }) // nolint: errcheck
	return "http://" + server.Addr()
}

func TestRequestBecomesAnEvent(t *testing.T) {
	fake := &fakePipeline{invoke: func(*core.Event) (*core.Response, error) {
		return &core.Response{StatusCode: 201, ContentType: "application/json", Headers: map[string]string{"X-Reply": "yes"}, Body: []byte(`{}`)}, nil
	}}
	url := serve(t, fake, 1024)
	request, _ := http.NewRequest(http.MethodPost, url+"/items/7?a=1&b=two&a=again", strings.NewReader("payload"))
	request.Header.Set("Content-Type", "text/plain")
	request.Header.Add("X-Multi", "one")
	request.Header.Add("X-Multi", "two")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != 201 || response.Header.Get("Content-Type") != "application/json" || response.Header.Get("X-Reply") != "yes" || string(body) != "{}" {
		t.Errorf("Unexpected response: %d %v %q", response.StatusCode, response.Header, body)
	}

	ev := fake.last
	if ev.Interface != "http" || ev.Name != "api" || ev.Method != "POST" || ev.Path != "/items/7" || ev.URL != "/items/7?a=1&b=two&a=again" ||
		ev.ContentType != "text/plain" || string(ev.Body) != "payload" || len(ev.ID) != 32 || ev.Timestamp.IsZero() {
		t.Errorf("Unexpected event: %+v", ev)
	}
	if ev.Fields["a"] != "1" || ev.Fields["b"] != "two" || ev.Headers["X-Multi"] != "one, two" {
		t.Errorf("Unexpected fields %v or headers %v", ev.Fields, ev.Headers)
	}
	if fake.call.Operation != "POST" || fake.call.StatusAttribute != "http.response.status_code" || fake.call.Carrier == nil {
		t.Errorf("Unexpected call: %+v", fake.call)
	}
}

func TestBodyOfRequestsWithoutOne(t *testing.T) {
	fake := &fakePipeline{invoke: func(*core.Event) (*core.Response, error) { return &core.Response{StatusCode: 200}, nil }}
	url := serve(t, fake, 1024)
	for method, hasBody := range map[string]bool{http.MethodGet: false, http.MethodDelete: true, http.MethodPost: true} {
		request, _ := http.NewRequest(method, url+"/", nil)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if (fake.last.Body != nil) != hasBody || len(fake.last.Body) != 0 {
			t.Errorf("%s without a body: expected a body %v, got %#v", method, hasBody, fake.last.Body)
		}
	}
}

func TestGatewayErrorsAreNamed(t *testing.T) {
	var failure error
	fake := &fakePipeline{invoke: func(*core.Event) (*core.Response, error) { return nil, failure }}
	url := serve(t, fake, 1024)
	for err, expected := range map[error]struct {
		status int
		reason string
	}{
		core.ErrBusy:           {503, "busy"},
		core.ErrTimeout:        {504, "timeout"},
		core.ErrUpstream:       {502, "upstream"},
		core.ErrShutdown:       {503, "shutdown"},
		errors.New("internal"): {500, ""},
	} {
		failure = err
		response, getErr := http.Get(url + "/")
		if getErr != nil {
			t.Fatal(getErr)
		}
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode != expected.status || response.Header.Get(core.GatewayErrorHeader) != expected.reason || len(body) != 0 {
			t.Errorf("%v: expected %d %q with no body, got %d %q %q", err, expected.status, expected.reason,
				response.StatusCode, response.Header.Get(core.GatewayErrorHeader), body)
		}
	}
}

func TestALimitOnTheBodyIsRequired(t *testing.T) {
	for _, size := range []int64{0, -1} {
		if _, err := New(Options{Name: "api", Address: "127.0.0.1:0", MaxBodySize: size, Pipeline: &fakePipeline{}}); err == nil {
			t.Errorf("Expected an interface without a body limit (%d) to be refused", size)
		}
	}
}

func TestBodyOverTheLimit(t *testing.T) {
	called := false
	fake := &fakePipeline{invoke: func(*core.Event) (*core.Response, error) {
		called = true
		return &core.Response{StatusCode: 200}, nil
	}}
	url := serve(t, fake, 16)
	response, err := http.Post(url+"/", "text/plain", strings.NewReader(strings.Repeat("x", 1000)))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusRequestEntityTooLarge || called {
		t.Errorf("Expected 413 without calling the workload, got %d, called %v", response.StatusCode, called)
	}
}

func TestStreamedResponse(t *testing.T) {
	var streamErr error
	fake := &fakePipeline{invoke: func(*core.Event) (*core.Response, error) {
		chunks := make(chan []byte, 2)
		chunks <- []byte("one,")
		chunks <- []byte("two")
		close(chunks)
		return &core.Response{StatusCode: 200, ContentType: "text/plain", Stream: chunks, StreamErr: func() error { return streamErr }}, nil
	}}
	url := serve(t, fake, 1024)
	response, err := http.Get(url + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if string(body) != "one,two" {
		t.Errorf("Unexpected stream %q", body)
	}

	// a stream that ends early cuts the connection: the client must not take it for complete
	streamErr = core.ErrUpstream
	response, err = http.Get(url + "/")
	if err == nil {
		_, err = io.ReadAll(response.Body)
		response.Body.Close()
	}
	if err == nil {
		t.Error("Expected the client to see a broken response for a stream that ended early")
	}
}

// blockingPipeline holds every call until its context is done.
type blockingPipeline struct {
	entered   chan struct{}
	cancelled chan struct{}
}

func (b *blockingPipeline) Invoke(ctx context.Context, _ pipeline.Call, _ *core.Event) (*core.Response, error) {
	close(b.entered)
	<-ctx.Done()
	close(b.cancelled)
	return nil, ctx.Err()
}

func (b *blockingPipeline) TryInvoke(ctx context.Context, call pipeline.Call, ev *core.Event) (*core.Response, error) {
	return b.Invoke(ctx, call, ev)
}

func (b *blockingPipeline) Stream(context.Context, pipeline.Call, func(context.Context) (int, error)) error {
	return errors.New("not used")
}

// A call still in flight when the shutdown deadline passes is cancelled: the
// workload must not be stopped under it while it goes on.
func TestShutdownPastDeadlineCancelsCallsInFlight(t *testing.T) {
	blocking := &blockingPipeline{entered: make(chan struct{}), cancelled: make(chan struct{})}
	server, err := New(Options{Name: "api", Address: "127.0.0.1:0", MaxBodySize: 1024, Pipeline: blocking})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	go http.Get("http://" + server.Addr()) // nolint: errcheck
	select {
	case <-blocking.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the call did not reach the pipeline")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := server.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Shutdown returned %v, want a deadline error", err)
	}
	select {
	case <-blocking.cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("the call in flight was not cancelled after the deadline")
	}
}

func TestAClientBehindAStreamThatWasCutIsNotWaitedFor(t *testing.T) {
	// A stream that the workload ends itself, for a reader that is too far
	// behind: the client reads nothing, and the write to it would wait.
	chunks, cut := make(chan []byte), make(chan struct{})
	feeding := make(chan struct{})
	fake := &fakePipeline{invoke: func(*core.Event) (*core.Response, error) {
		go func() {
			defer close(chunks)
			chunk := make([]byte, 64<<10)
			for {
				select {
				case chunks <- chunk:
				case <-feeding:
					return
				}
			}
		}()
		return &core.Response{StatusCode: 200, ContentType: "application/octet-stream", Stream: chunks, StreamCut: cut,
			StreamErr: func() error { return errors.New("the stream is read too slowly") }}, nil
	}}
	server, err := New(Options{Name: "api", Address: "127.0.0.1:0", MaxBodySize: 1024, Pipeline: fake})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", server.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n")) // nolint: errcheck
	// the buffers between the two fill, and the write waits
	time.Sleep(300 * time.Millisecond)
	close(cut)
	close(feeding)
	// the call is over at once: nothing is in flight when the interface stops
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	began := time.Now()
	if err := server.Shutdown(ctx); err != nil {
		t.Errorf("The interface still had the call of a client that reads nothing: %v", err)
	}
	if elapsed := time.Since(began); elapsed > time.Second {
		t.Errorf("The stop waited %s for a client that reads nothing", elapsed)
	}
	// and the client finds its connection cut, not an answer that ended well
	conn.SetReadDeadline(time.Now().Add(5 * time.Second)) // nolint: errcheck
	answer, err := io.ReadAll(conn)
	if strings.HasSuffix(string(answer), "0\r\n\r\n") {
		t.Errorf("The client got an answer that ends well, of %d bytes (%v)", len(answer), err)
	}
}

func TestACallIsNamedByItsRoute(t *testing.T) {
	routes, err := serving.NewRoutes([]string{"/items/{id}"})
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakePipeline{invoke: func(*core.Event) (*core.Response, error) { return &core.Response{StatusCode: 200}, nil }}
	server, err := New(Options{Name: "api", Address: "127.0.0.1:0", MaxBodySize: 1024, Pipeline: fake, Routes: routes})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Shutdown(context.Background()) }) // nolint: errcheck
	for path, want := range map[string]string{"/items/7": "GET /items/{id}", "/other": "GET"} {
		response, err := http.Get("http://" + server.Addr() + path)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != 200 || fake.call.Operation != want || fake.last.Path != path {
			t.Errorf("%s: status %d, named %q", path, response.StatusCode, fake.call.Operation)
		}
		route := ""
		for _, kv := range fake.call.Attributes {
			if kv.Key == serving.AttrRoute {
				route = kv.Value.AsString()
			}
		}
		if (path == "/other") != (route == "") {
			t.Errorf("%s: %s is %q", path, serving.AttrRoute, route)
		}
	}
}
