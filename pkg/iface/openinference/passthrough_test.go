// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package openinference

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
	pb "github.com/scc-digitalhub/digitalhub-serverless/pkg/proto/inference/v2"
)

// modelServer is a workload that already speaks the protocol: the event
// path of this package, in front of a function that gives back its inputs as
// outputs. It stands for a model server behind the gateway.
type modelServer struct {
	rest, grpc string
	calls      atomic.Int32
	seen       atomic.Value // the headers of the last inference
	conn       *grpc.ClientConn
	transport  *http.Transport
	// without is what the workload is said not to serve
	withoutHTTP, withoutGRPC bool
}

func (m *modelServer) Invoke(context.Context, *core.Event) (*core.Response, error) {
	return nil, core.ErrUnsupported
}
func (m *modelServer) Ready(context.Context) error { return nil }
func (m *modelServer) Close(context.Context) error { return nil }
func (m *modelServer) Transport() http.RoundTripper {
	return m.transport
}
func (m *modelServer) BaseURL() *url.URL {
	if m.withoutHTTP {
		return nil
	}
	base, _ := url.Parse("http://" + m.rest)
	return base
}
func (m *modelServer) Conn() *grpc.ClientConn {
	if m.withoutGRPC {
		return nil
	}
	return m.conn
}

func newModelServer(t *testing.T) *modelServer {
	t.Helper()
	server := &modelServer{transport: &http.Transport{DisableCompression: true}}
	t.Cleanup(server.transport.CloseIdleConnections)
	function := &testWorkload{invoke: func(_ context.Context, ev *core.Event) (*core.Response, error) {
		server.calls.Add(1)
		server.seen.Store(ev.Headers)
		var request RESTInferenceRequest
		if err := decodeJSON(ev.Body, &request); err != nil {
			return &core.Response{StatusCode: 400, Body: []byte(`{"error": "bad request"}`)}, nil
		}
		if len(request.Inputs) > 0 && request.Inputs[0].Name == "fail" {
			return &core.Response{StatusCode: 422, ContentType: "application/json", Body: []byte(`{"error": "the model refuses this input"}`)}, nil
		}
		outputs := make([]map[string]any, len(request.Inputs))
		for index, input := range request.Inputs {
			outputs[index] = map[string]any{"name": "out_" + input.Name, "datatype": input.Datatype, "shape": input.Shape, "data": input.Data}
		}
		body, _ := json.Marshal(map[string]any{"model_name": "resnet", "model_version": "3", "id": request.ID, "outputs": outputs})
		return &core.Response{StatusCode: 200, ContentType: "application/json", Body: body}, nil
	}}
	configuration, err := NewConfiguration(func(target any) error {
		return json.Unmarshal(fmt.Appendf(nil, `{"name": "backend", "model_name": "resnet", "model_version": "3", "rest_port": %d, "grpc_port": %d,
			"input_tensors": [{"name": "x", "datatype": "FP32", "shape": [1, 3]}]}`, freeTestPort(t), freeTestPort(t)), target)
	})
	if err != nil {
		t.Fatal(err)
	}
	backend, err := New(Options{Configuration: configuration, Workload: function, Pipeline: directPipeline{workload: function}, Platform: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if err := backend.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { backend.Shutdown(context.Background()) }) // nolint: errcheck
	server.rest, server.grpc = backend.RESTAddr(), backend.GRPCAddr()
	server.conn = dialGRPC(t, server.grpc)
	return server
}

func dialGRPC(t *testing.T, address string) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient("passthrough:///"+address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// counted is a pipeline that counts the calls it was given, so that a test
// can wait for the span of each: a span ends after the answer of its call
// has reached the client.
type counted struct {
	pipeline.Pipeline
	started atomic.Int64
}

func (c *counted) Stream(ctx context.Context, call pipeline.Call, fn func(context.Context) (int, error)) error {
	c.started.Add(1)
	return c.Pipeline.Stream(ctx, call, fn)
}

// CaptureBody lets the pipeline behind the count capture the content of calls.
func (c *counted) CaptureBody(direction pipeline.Direction, contentType, contentEncoding string) *pipeline.Capture {
	if capturer, can := c.Pipeline.(pipeline.ContentCapturer); can {
		return capturer.CaptureBody(direction, contentType, contentEncoding)
	}
	return nil
}

type front struct {
	t      *testing.T
	server *modelServer
	spans  *tracetest.SpanRecorder
	REST   string           // of the gateway
	conn   *grpc.ClientConn // to the gateway
	direct *grpc.ClientConn // to the model server
	client pb.GRPCInferenceServiceClient
	calls  *counted
}

// passThrough puts the interface, with a real pipeline, in front of a model
// server; attributes are added to the configuration of the interface.
func passThrough(t *testing.T, server *modelServer, attributes string) *front {
	t.Helper()
	return passThroughWith(t, server, attributes, pipeline.Options{})
}

// passThroughWith is passThrough with options of the pipeline.
func passThroughWith(t *testing.T, server *modelServer, attributes string, options pipeline.Options) *front {
	t.Helper()
	spans := tracetest.NewSpanRecorder()
	options.QueueTimeout, options.TracerProvider = time.Second, sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	gateway, err := pipeline.New(server, options)
	if err != nil {
		t.Fatal(err)
	}
	configuration, err := NewConfiguration(func(target any) error {
		return json.Unmarshal(fmt.Appendf(nil, `{"name": "models", "rest_port": %d, "grpc_port": %d %s}`, freeTestPort(t), freeTestPort(t), attributes), target)
	})
	if err != nil {
		t.Fatal(err)
	}
	calls := &counted{Pipeline: gateway}
	relayed, err := NewPassThrough(Options{Configuration: configuration, Workload: server, Pipeline: calls})
	if err != nil {
		t.Fatal(err)
	}
	if err := relayed.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		relayed.Shutdown(ctx) // nolint: errcheck
	})
	f := &front{t: t, server: server, spans: spans, calls: calls, direct: server.conn}
	if address := relayed.RESTAddr(); address != "" {
		f.REST = "http://" + strings.Replace(address, "[::]", "127.0.0.1", 1)
	}
	if address := relayed.GRPCAddr(); address != "" {
		f.conn = dialGRPC(t, strings.Replace(address, "[::]", "127.0.0.1", 1))
		f.client = pb.NewGRPCInferenceServiceClient(f.conn)
	}
	return f
}

func (f *front) span() map[string]string {
	f.t.Helper()
	// every call made so far has ended its span
	deadline := time.Now().Add(2 * time.Second)
	for (f.calls.started.Load() == 0 || int64(len(f.spans.Ended())) < f.calls.started.Load()) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	ended := f.spans.Ended()
	if len(ended) == 0 || int64(len(ended)) < f.calls.started.Load() {
		f.t.Fatalf("%d spans ended of %d calls", len(ended), f.calls.started.Load())
	}
	last := ended[len(ended)-1]
	found := map[string]string{"name": last.Name(), "status": last.Status().Code.String()}
	for _, kv := range last.Attributes() {
		found[string(kv.Key)] = kv.Value.Emit()
	}
	return found
}

func do(t *testing.T, method, target, body string, headers ...string) (int, http.Header, string) {
	t.Helper()
	request, _ := http.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	for index := 0; index+1 < len(headers); index += 2 {
		request.Header.Set(headers[index], headers[index+1])
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	answer, _ := io.ReadAll(response.Body)
	return response.StatusCode, response.Header, string(answer)
}

const inferBody = `{"id": "r1", "inputs": [{"name": "x", "datatype": "FP32", "shape": [1, 3], "data": [1.5, 2.5, 3.5]}]}`

func rawRequest(name string) *pb.ModelInferRequest {
	raw := make([]byte, 12)
	for index, value := range []float32{1.5, 2.5, 3.5} {
		binary.LittleEndian.PutUint32(raw[index*4:], math.Float32bits(value))
	}
	return &pb.ModelInferRequest{
		ModelName: "resnet", ModelVersion: "3", Id: "r2",
		Inputs:           []*pb.ModelInferRequest_InferInputTensor{{Name: name, Datatype: "FP32", Shape: []int64{1, 3}}},
		RawInputContents: [][]byte{raw},
	}
}

func TestRESTIsRelayedToTheModelServer(t *testing.T) {
	server := newModelServer(t)
	f := passThrough(t, server, "")
	direct := "http://" + server.rest
	for _, request := range []struct{ method, path, body string }{
		{http.MethodPost, "/v2/models/resnet/infer", inferBody},
		{http.MethodPost, "/v2/models/resnet/versions/3/infer", inferBody},
		{http.MethodPost, "/v2/models/resnet/infer", `{"inputs": [{"name": "fail", "datatype": "FP32", "shape": [1], "data": [1]}]}`},
		{http.MethodPost, "/v2/models/resnet/infer", `{"inputs": [{"name": "x", "datatype": "FP32", "shape": [2], "data": [1]}]}`},
		{http.MethodPost, "/v2/models/other/infer", inferBody},
		{http.MethodGet, "/v2/models/resnet", ""},
		{http.MethodGet, "/v2/models/resnet/ready", ""},
		{http.MethodGet, "/v2/health/live", ""},
		{http.MethodGet, "/v2/health/ready", ""},
		{http.MethodGet, "/v2", ""},
		{http.MethodGet, "/v2/repository/index", ""},
		{http.MethodGet, "/metrics", ""},
	} {
		wantStatus, wantHeaders, want := do(t, request.method, direct+request.path, request.body)
		gotStatus, gotHeaders, got := do(t, request.method, f.REST+request.path, request.body)
		if gotStatus != wantStatus || got != want || gotHeaders.Get("Content-Type") != wantHeaders.Get("Content-Type") {
			t.Errorf("%s %s: through the gateway %d %q, directly %d %q", request.method, request.path, gotStatus, got, wantStatus, want)
		}
		if gotHeaders.Get(core.GatewayErrorHeader) != "" {
			t.Errorf("%s %s: an answer of the model server carries %s", request.method, request.path, core.GatewayErrorHeader)
		}
	}

	do(t, http.MethodPost, f.REST+"/v2/models/resnet/versions/3/infer", inferBody)
	span := f.span()
	if span["name"] != "POST /v2/models/{model}/versions/{version}/infer" || span["dh.model.name"] != "resnet" || span["dh.model.version"] != "3" ||
		span["http.response.status_code"] != "200" || span["dh.interface"] != "openinference" {
		t.Errorf("Span: %v", span)
	}
	// the model server can continue the trace
	if headers, _ := server.seen.Load().(map[string]string); !strings.HasPrefix(headers["Traceparent"]+headers["traceparent"], "00-") {
		t.Errorf("No trace context at the model server: %v", server.seen.Load())
	}
	do(t, http.MethodGet, f.REST+"/v2/repository/index", "")
	if span := f.span(); span["name"] != "GET" {
		t.Errorf("An unknown route is named %q", span["name"])
	}
}

func TestGRPCIsRelayedToTheModelServer(t *testing.T) {
	server := newModelServer(t)
	f := passThrough(t, server, "")
	ctx := metadata.AppendToOutgoingContext(context.Background(), "x-tenant", "a")
	directClient := pb.NewGRPCInferenceServiceClient(f.direct)

	want, err := directClient.ModelInfer(ctx, rawRequest("x"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.client.ModelInfer(ctx, rawRequest("x"))
	if err != nil || !proto.Equal(got, want) {
		t.Fatalf("Through the gateway %v, %v\ndirectly %v", got, err, want)
	}
	if len(got.GetRawOutputContents()) != 1 || got.GetOutputs()[0].GetName() != "out_x" || got.GetModelName() != "resnet" {
		t.Errorf("The answer: %v", got)
	}
	span := f.span()
	if span["name"] != "inference.GRPCInferenceService/ModelInfer" || span["dh.model.name"] != "resnet" || span["dh.model.version"] != "3" || span["rpc.grpc.status_code"] != "0" {
		t.Errorf("Span: %v", span)
	}

	// the errors of the model server are its own
	_, wantErr := directClient.ModelInfer(ctx, rawRequest("fail"))
	_, gotErr := f.client.ModelInfer(ctx, rawRequest("fail"))
	if status.Code(gotErr) != status.Code(wantErr) || status.Convert(gotErr).Message() != status.Convert(wantErr).Message() || status.Code(gotErr) != codes.InvalidArgument {
		t.Errorf("Through the gateway %v, directly %v", gotErr, wantErr)
	}

	// and so are the other calls of the service
	live, err := f.client.ServerLive(ctx, &pb.ServerLiveRequest{})
	if err != nil || !live.GetLive() {
		t.Errorf("ServerLive: %v, %v", live, err)
	}
	ready, err := f.client.ModelReady(ctx, &pb.ModelReadyRequest{Name: "other"})
	if err != nil || ready.GetReady() {
		t.Errorf("ModelReady of a model the server does not have: %v, %v", ready, err)
	}
	if span := f.span(); span["dh.model.name"] != "other" {
		t.Errorf("Span of ModelReady: %v", span)
	}
	wantMetadata, _ := directClient.ModelMetadata(ctx, &pb.ModelMetadataRequest{Name: "resnet"})
	gotMetadata, err := f.client.ModelMetadata(ctx, &pb.ModelMetadataRequest{Name: "resnet"})
	if err != nil || !proto.Equal(gotMetadata, wantMetadata) || gotMetadata.GetInputs()[0].GetName() != "x" {
		t.Errorf("ModelMetadata: %v, %v", gotMetadata, err)
	}
}

func TestRequestsAreCheckedWhenAsked(t *testing.T) {
	server := newModelServer(t)
	f := passThrough(t, server, `, "validate": true`)
	badShape := `{"inputs": [{"name": "x", "datatype": "FP32", "shape": [2, 2], "data": [1, 2, 3]}]}`

	// a request that is well formed passes, as it was sent
	_, _, want := do(t, http.MethodPost, "http://"+server.rest+"/v2/models/resnet/infer", inferBody)
	status200, _, got := do(t, http.MethodPost, f.REST+"/v2/models/resnet/infer", inferBody)
	if status200 != 200 || got != want {
		t.Errorf("A valid request: %d %q", status200, got)
	}
	calls := server.calls.Load()

	// one that is not is refused by the gateway, and the model server is not asked
	statusCode, headers, body := do(t, http.MethodPost, f.REST+"/v2/models/resnet/infer", badShape)
	if statusCode != 400 || !strings.Contains(body, `input[0] \"x\"`) || headers.Get("Content-Type") != "application/json" || server.calls.Load() != calls {
		t.Errorf("An invalid request: %d %q after %d calls", statusCode, body, server.calls.Load()-calls)
	}
	if span := f.span(); span["http.response.status_code"] != "400" || span["dh.gateway.error"] != "" {
		t.Errorf("Span of the refused request: %v", span)
	}
	statusCode, _, body = do(t, http.MethodPost, f.REST+"/v2/models/resnet/infer", `{"inputs": `)
	if statusCode != 400 || !strings.Contains(body, "Invalid request format") {
		t.Errorf("A request that is not JSON: %d %q", statusCode, body)
	}
	// what the gateway cannot read is the model server's to judge
	statusCode, _, _ = do(t, http.MethodPost, f.REST+"/v2/models/resnet/infer", badShape, "Inference-Header-Content-Length", "10")
	if statusCode != 400 || server.calls.Load() != calls {
		t.Errorf("A request with binary data: %d", statusCode)
	}

	// the same over gRPC
	if _, err := f.client.ModelInfer(context.Background(), rawRequest("x")); err != nil {
		t.Errorf("A valid call: %v", err)
	}
	calls = server.calls.Load()
	invalid := rawRequest("x")
	invalid.Inputs[0].Shape = []int64{2, 2}
	_, err := f.client.ModelInfer(context.Background(), invalid)
	if status.Code(err) != codes.InvalidArgument || server.calls.Load() != calls {
		t.Errorf("An invalid call: %v after %d calls", err, server.calls.Load()-calls)
	}
	if span := f.span(); span["rpc.grpc.status_code"] != "3" || span["dh.model.name"] != "resnet" {
		t.Errorf("Span of the refused call: %v", span)
	}
}

func TestGRPCInFrontOfARESTOnlyModelServer(t *testing.T) {
	server := newModelServer(t)
	server.withoutGRPC = true
	f := passThrough(t, server, `, "translate": true`)
	ctx := metadata.AppendToOutgoingContext(context.Background(), "x-tenant", "a")
	// the gRPC port of the model server itself says what the answers should be
	directClient := pb.NewGRPCInferenceServiceClient(f.direct)

	want, err := directClient.ModelInfer(ctx, rawRequest("x"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.client.ModelInfer(ctx, rawRequest("x"))
	if err != nil || !proto.Equal(got, want) {
		t.Fatalf("Translated %v, %v\ndirectly %v", got, err, want)
	}
	span := f.span()
	if span["name"] != "inference.GRPCInferenceService/ModelInfer" || span["dh.model.name"] != "resnet" || span["dh.translated.route"] != "POST /v2/models/resnet/versions/3/infer" {
		t.Errorf("Span: %v", span)
	}
	// the model server can continue the trace
	if headers, _ := server.seen.Load().(map[string]string); !strings.HasPrefix(headers["traceparent"], "00-") {
		t.Errorf("Headers at the model server: %v", headers)
	}

	// typed contents come back typed
	typed := rawRequest("x")
	typed.RawInputContents = nil
	typed.Inputs[0].Contents = &pb.InferTensorContents{Fp32Contents: []float32{1.5, 2.5, 3.5}}
	want, _ = directClient.ModelInfer(ctx, typed)
	got, err = f.client.ModelInfer(ctx, typed)
	if err != nil || !proto.Equal(got, want) || len(got.GetRawOutputContents()) != 0 {
		t.Errorf("Translated %v, %v\ndirectly %v", got, err, want)
	}

	// an error of the model server keeps its message
	_, err = f.client.ModelInfer(ctx, rawRequest("fail"))
	if status.Code(err) != codes.InvalidArgument || status.Convert(err).Message() != "the model refuses this input" {
		t.Errorf("Got %v", err)
	}
	// a request that cannot be turned into JSON is refused before
	invalid := rawRequest("x")
	invalid.Inputs[0].Shape = []int64{7}
	if _, err := f.client.ModelInfer(ctx, invalid); status.Code(err) != codes.InvalidArgument {
		t.Errorf("Got %v", err)
	}

	// the rest of the service is asked of the model server too
	if live, err := f.client.ServerLive(ctx, &pb.ServerLiveRequest{}); err != nil || !live.GetLive() {
		t.Errorf("ServerLive: %v, %v", live, err)
	}
	if ready, err := f.client.ServerReady(ctx, &pb.ServerReadyRequest{}); err != nil || !ready.GetReady() {
		t.Errorf("ServerReady: %v, %v", ready, err)
	}
	if ready, err := f.client.ModelReady(ctx, &pb.ModelReadyRequest{Name: "resnet"}); err != nil || !ready.GetReady() {
		t.Errorf("ModelReady: %v, %v", ready, err)
	}
	if ready, err := f.client.ModelReady(ctx, &pb.ModelReadyRequest{Name: "other"}); err != nil || ready.GetReady() {
		t.Errorf("ModelReady of a model the server does not have: %v, %v", ready, err)
	}
	wantServer, _ := directClient.ServerMetadata(ctx, &pb.ServerMetadataRequest{})
	if gotServer, err := f.client.ServerMetadata(ctx, &pb.ServerMetadataRequest{}); err != nil || !proto.Equal(gotServer, wantServer) {
		t.Errorf("ServerMetadata: %v, %v", gotServer, err)
	}
	wantModel, _ := directClient.ModelMetadata(ctx, &pb.ModelMetadataRequest{Name: "resnet"})
	if gotModel, err := f.client.ModelMetadata(ctx, &pb.ModelMetadataRequest{Name: "resnet"}); err != nil || !proto.Equal(gotModel, wantModel) {
		t.Errorf("ModelMetadata: %v, %v\nwant %v", gotModel, err, wantModel)
	}
	if _, err := f.client.ModelMetadata(ctx, &pb.ModelMetadataRequest{Name: "other"}); status.Code(err) != codes.NotFound {
		t.Errorf("ModelMetadata of a model the server does not have: %v", err)
	}
}

func TestMetadataOfATranslatedCallBecomesHeaders(t *testing.T) {
	var seen atomic.Value
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Header.Clone())
		// a server that says it with the status alone
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(backend.Close)
	server := &modelServer{rest: strings.TrimPrefix(backend.URL, "http://"), withoutGRPC: true, transport: &http.Transport{}}
	f := passThrough(t, server, `, "translate": true`)
	ctx := metadata.AppendToOutgoingContext(context.Background(), "x-tenant", "a", "authorization", "Bearer k", "x-data-bin", "\x00\x01")
	if live, err := f.client.ServerLive(ctx, &pb.ServerLiveRequest{}); err != nil || !live.GetLive() {
		t.Fatalf("ServerLive: %v, %v", live, err)
	}
	headers, _ := seen.Load().(http.Header)
	if headers.Get("X-Tenant") != "a" || headers.Get("Authorization") != "Bearer k" || !strings.HasPrefix(headers.Get("Traceparent"), "00-") {
		t.Errorf("Headers at the model server: %v", headers)
	}
	// binary metadata has no place in a header, and what belongs to the
	// gRPC connection of the client stays there
	for name := range headers {
		if strings.HasSuffix(name, "-Bin") || strings.HasPrefix(name, "Grpc-") || name == "Te" {
			t.Errorf("The header %s reached the model server", name)
		}
	}
}

func TestATranslatedCallIsCapturedInItsJSONForm(t *testing.T) {
	server := newModelServer(t)
	server.withoutGRPC = true
	f := passThroughWith(t, server, `, "translate": true`, pipeline.Options{ContentCapture: true, ContentMaxBytes: 60})
	if _, err := f.client.ModelInfer(context.Background(), rawRequest("x")); err != nil {
		t.Fatal(err)
	}
	span := f.span()
	if !strings.HasPrefix(span["dh.request.body"], `{"id":"r2","inputs":[{"name":"x"`) || span["dh.request.body.truncated"] != "true" ||
		!strings.Contains(span["dh.response.body"], `"model_name":"resnet"`) || span["dh.response.content_type"] != "application/json" {
		t.Errorf("Span: %v", span)
	}
}

func TestAModelServerThatIsNotThere(t *testing.T) {
	listener, _ := net.Listen("tcp", "127.0.0.1:0")
	gone := listener.Addr().String()
	listener.Close()
	server := &modelServer{rest: gone, grpc: gone, transport: &http.Transport{}, conn: dialGRPC(t, gone)}

	f := passThrough(t, server, "")
	statusCode, headers, body := do(t, http.MethodPost, f.REST+"/v2/models/resnet/infer", inferBody)
	if statusCode != 502 || headers.Get(core.GatewayErrorHeader) != "upstream" || body != `{"error":"The workload is not available"}` {
		t.Errorf("REST: %d %q %q", statusCode, headers.Get(core.GatewayErrorHeader), body)
	}
	var trailer metadata.MD
	_, err := f.client.ModelInfer(context.Background(), rawRequest("x"), grpc.Trailer(&trailer))
	if status.Code(err) != codes.Unavailable || fmt.Sprint(trailer.Get("x-dh-gateway-error")) != "[upstream]" {
		t.Errorf("gRPC: %v with %v", err, trailer)
	}

	translated := passThrough(t, server, `, "translate": true, "enable_rest": false`)
	_, err = translated.client.ModelInfer(context.Background(), rawRequest("x"), grpc.Trailer(&trailer))
	if status.Code(err) != codes.Unavailable || fmt.Sprint(trailer.Get("x-dh-gateway-error")) != "[upstream]" {
		t.Errorf("Translated: %v with %v", err, trailer)
	}
	if translated.REST != "" {
		t.Error("The REST port is open though it is not enabled")
	}
}

func TestTheInterfaceMustFitTheModelServer(t *testing.T) {
	configuration := func(attributes string) *Configuration {
		parsed, err := NewConfiguration(func(target any) error { return json.Unmarshal([]byte(`{`+attributes+`}`), target) })
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	gateway, _ := pipeline.New(nil, pipeline.Options{})
	for _, c := range []struct {
		server     *modelServer
		attributes string
		want       string
	}{
		{&modelServer{withoutHTTP: true}, ``, "no workload.http: set it, or set enable_rest to false"},
		{&modelServer{withoutGRPC: true, transport: &http.Transport{}, rest: "127.0.0.1:1"}, ``, "set translate to true"},
		{&modelServer{withoutHTTP: true}, `"enable_rest": false, "translate": true`, "translate turns gRPC calls into REST requests"},
	} {
		_, err := NewPassThrough(Options{Configuration: configuration(c.attributes), Workload: c.server, Pipeline: gateway})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.attributes, err, c.want)
		}
	}
}

func TestRoutesAndLeadingFields(t *testing.T) {
	for path, want := range map[string]string{
		"/v2":                                  "/v2||",
		"/v2/":                                 "/v2||",
		"/v2/health/live":                      "/v2/health/live||",
		"/v2/models/m":                         "/v2/models/{model}|m|",
		"/v2/models/m/ready":                   "/v2/models/{model}/ready|m|",
		"/v2/models/m/infer":                   "/v2/models/{model}/infer|m|",
		"/v2/models/m/versions/7":              "/v2/models/{model}/versions/{version}|m|7",
		"/v2/models/m/versions/7/infer":        "/v2/models/{model}/versions/{version}/infer|m|7",
		"/v2/models/m/generate_stream":         "|m|",
		"/v2/models/m/versions/7/explain/more": "|m|7",
		"/v2/models/":                          "||",
		"/v2/repository/models/m/load":         "||",
		"/v1/models/m:predict":                 "||",
		"/":                                    "||",
	} {
		template, model, version := route(path)
		if got := template + "|" + model + "|" + version; got != want {
			t.Errorf("%s: got %q, want %q", path, got, want)
		}
	}

	request := rawRequest("x")
	request.RawInputContents = [][]byte{bytes.Repeat([]byte{1}, 4096)}
	encoded, _ := proto.Marshal(request)
	if got := leadingStrings(encoded[:1024], 2); got[0] != "resnet" || got[1] != "3" {
		t.Errorf("Got %q", got)
	}
	unversioned, _ := proto.Marshal(&pb.ModelReadyRequest{Name: "only-a-name"})
	if got := leadingStrings(unversioned, 2); got[0] != "only-a-name" || got[1] != "" {
		t.Errorf("Got %q", got)
	}
	// cut in the middle of a field, empty, or not a message at all
	for _, message := range [][]byte{nil, encoded[:3], {0xff, 0xff, 0xff}, {0x0a, 0x7f, 'x'}, {0x08, 0x01}} {
		if got := leadingStrings(message, 2); got[0] != "" && string(message[:1]) != "\x0a" {
			t.Errorf("%v: got %q", message, got)
		}
	}
}
