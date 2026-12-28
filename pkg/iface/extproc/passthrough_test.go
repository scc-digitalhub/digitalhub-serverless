// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package extproc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	epb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/extproc/extproctest"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/relay"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
)

// processorServer is a workload that is an external processor already.
type processorServer struct{ conn *grpc.ClientConn }

func (p processorServer) Invoke(context.Context, *core.Event) (*core.Response, error) {
	return nil, core.ErrUnsupported
}
func (p processorServer) Ready(context.Context) error { return nil }
func (p processorServer) Close(context.Context) error { return nil }
func (p processorServer) Conn() *grpc.ClientConn      { return p.conn }

type front struct {
	client    epb.ExternalProcessorClient
	conn      *grpc.ClientConn
	direct    epb.ExternalProcessorClient
	processor *extproctest.Processor
	spans     *tracetest.SpanRecorder
	metrics   *sdkmetric.ManualReader
	relay     *PassThrough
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

// inFront puts the interface, with a real pipeline, in front of a processor.
func inFront(t *testing.T, attributes string) *front {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	processor, backend := extproctest.Serve(listener)
	t.Cleanup(backend.Stop)
	workload := processorServer{conn: dialGRPC(t, listener.Addr().String())}

	spans, metrics := tracetest.NewSpanRecorder(), sdkmetric.NewManualReader()
	meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(metrics))
	gateway, err := pipeline.New(workload, pipeline.Options{
		QueueTimeout: time.Second, TracerProvider: sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)), MeterProvider: meters,
	})
	if err != nil {
		t.Fatal(err)
	}
	configuration, err := NewPassThroughConfiguration(func(target any) error {
		return json.Unmarshal(fmt.Appendf(nil, `{"kind": "extproc", "name": "filter", "port": %d %s}`, freePort(t), attributes), target)
	})
	if err != nil {
		t.Fatal(err)
	}
	relayed, err := NewPassThrough(PassThroughOptions{Configuration: configuration, Upstream: workload, Pipeline: gateway, MeterProvider: meters})
	if err != nil {
		t.Fatal(err)
	}
	if err := relayed.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		relayed.Shutdown(ctx) // nolint: errcheck
	})
	conn := dialGRPC(t, relayed.Addr())
	return &front{
		client: epb.NewExternalProcessorClient(conn), conn: conn, direct: epb.NewExternalProcessorClient(workload.conn),
		processor: processor, spans: spans, metrics: metrics, relay: relayed,
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

// span returns the attributes of the last span that ended, once count have.
func (f *front) span(t *testing.T, count int) map[string]string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for len(f.spans.Ended()) < count && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	ended := f.spans.Ended()
	if len(ended) < count {
		t.Fatalf("%d spans ended, of %d", len(ended), count)
	}
	last := ended[len(ended)-1]
	found := map[string]string{"name": last.Name()}
	for _, kv := range last.Attributes() {
		found[string(kv.Key)] = kv.Value.Emit()
	}
	return found
}

func headersOf(path string) *epb.ProcessingRequest {
	return &epb.ProcessingRequest{Request: &epb.ProcessingRequest_RequestHeaders{RequestHeaders: &epb.HttpHeaders{
		Headers: &corev3.HeaderMap{Headers: []*corev3.HeaderValue{
			{Key: ":method", RawValue: []byte("POST")}, {Key: ":path", RawValue: []byte(path)},
		}},
	}}}
}

// exchange sends the messages of Envoy on one stream and returns the answers.
func exchange(t *testing.T, client epb.ExternalProcessorClient, ctx context.Context, requests ...*epb.ProcessingRequest) []*epb.ProcessingResponse {
	t.Helper()
	stream, err := client.Process(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var answers []*epb.ProcessingResponse
	for _, request := range requests {
		if err := stream.Send(request); err != nil {
			t.Fatal(err)
		}
		answer, err := stream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		answers = append(answers, answer)
	}
	stream.CloseSend() // nolint: errcheck
	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("The stream ended with %v", err)
	}
	return answers
}

func TestTheStreamsOfAProcessorAreRelayed(t *testing.T) {
	f := inFront(t, "")
	requests := []*epb.ProcessingRequest{
		headersOf("/items"),
		{Request: &epb.ProcessingRequest_RequestBody{RequestBody: &epb.HttpBody{Body: []byte("a body, "), EndOfStream: false}}},
		{Request: &epb.ProcessingRequest_RequestBody{RequestBody: &epb.HttpBody{Body: make([]byte, 100<<10), EndOfStream: true}}},
		{Request: &epb.ProcessingRequest_ResponseHeaders{ResponseHeaders: &epb.HttpHeaders{}}},
		{Request: &epb.ProcessingRequest_ResponseBody{ResponseBody: &epb.HttpBody{Body: []byte("an answer"), EndOfStream: true}}},
		{Request: &epb.ProcessingRequest_ResponseTrailers{ResponseTrailers: &epb.HttpTrailers{}}},
	}
	ctx := metadata.AppendToOutgoingContext(context.Background(), "x-request-id", "r-1")
	through := exchange(t, f.client, ctx, requests...)
	direct := exchange(t, f.direct, ctx, requests...)
	// what the processor answers comes back as it is
	for index := range direct {
		if !proto.Equal(through[index], direct[index]) {
			t.Errorf("Answer %d through the gateway: %v; directly: %v", index, through[index], direct[index])
		}
	}
	if mutation := through[0].GetRequestHeaders().GetResponse().GetHeaderMutation().GetSetHeaders(); len(mutation) != 1 || mutation[0].GetHeader().GetKey() != "x-processed" {
		t.Errorf("The first answer: %v", through[0])
	}
	if seen, _ := f.processor.Metadata.Load().(metadata.MD); fmt.Sprint(seen.Get("x-request-id")) != "[r-1]" {
		t.Errorf("Metadata at the processor: %v", seen)
	}

	// what the gateway knows of the stream: how long it lasted, and how
	// many messages of which phase passed
	span := f.span(t, 1)
	if span["name"] != "envoy.service.ext_proc.v3.ExternalProcessor/Process" || span["dh.interface"] != "extproc" || span["dh.interface.name"] != "filter" ||
		span["rpc.grpc.status_code"] != "0" {
		t.Errorf("Span: %v", span)
	}
	for name, want := range map[string]string{
		"dh.extproc.messages.received": "6", "dh.extproc.messages.sent": "6",
		"dh.extproc.phase.request_headers": "1", "dh.extproc.phase.request_body": "2", "dh.extproc.phase.response_headers": "1",
		"dh.extproc.phase.response_body": "1", "dh.extproc.phase.response_trailers": "1", "dh.extproc.phase.request_trailers": "",
		"dh.extproc.immediate_response": "",
	} {
		if span[name] != want {
			t.Errorf("Span: %s is %q, want %q", name, span[name], want)
		}
	}
	if got := f.points(t); got["received request_body"] != 2 || got["sent request_headers"] != 1 || got["sent response_trailers"] != 1 || len(got) != 10 {
		t.Errorf("Messages in the metrics: %v", got)
	}
}

func (f *front) points(t *testing.T) map[string]int64 {
	t.Helper()
	var collected metricdata.ResourceMetrics
	if err := f.metrics.Collect(context.Background(), &collected); err != nil {
		t.Fatal(err)
	}
	found := map[string]int64{}
	for _, scope := range collected.ScopeMetrics {
		for _, current := range scope.Metrics {
			if sum, is := current.Data.(metricdata.Sum[int64]); is && current.Name == "dh.extproc.messages" {
				for _, point := range sum.DataPoints {
					direction, _ := point.Attributes.Value(attribute.Key("direction"))
					phase, _ := point.Attributes.Value(attribute.Key("dh.extproc.phase"))
					found[direction.AsString()+" "+phase.AsString()] += point.Value
				}
			}
		}
	}
	return found
}

func TestAnAnswerOfTheProcessorItselfIsSeen(t *testing.T) {
	f := inFront(t, "")
	answers := exchange(t, f.client, context.Background(), headersOf("/deny"))
	if immediate := answers[0].GetImmediateResponse(); immediate == nil || string(immediate.GetBody()) != "denied by the processor" {
		t.Fatalf("The answer: %v", answers[0])
	}
	if span := f.span(t, 1); span["dh.extproc.immediate_response"] != "true" || span["dh.extproc.messages.sent"] != "1" {
		t.Errorf("Span: %v", span)
	}
	if got := f.points(t); got["sent immediate_response"] != 1 {
		t.Errorf("Messages in the metrics: %v", got)
	}
}

func TestWhatIsNotAStreamOfTheProcessorIsRelayedToo(t *testing.T) {
	f := inFront(t, "")
	// the health of the processor, which Envoy may ask of its cluster
	answer, err := healthpb.NewHealthClient(f.conn).Check(context.Background(), &healthpb.HealthCheckRequest{})
	if err != nil || answer.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Errorf("Health: %v, %v", answer, err)
	}
	if span := f.span(t, 1); span["name"] != "grpc.health.v1.Health/Check" || span["dh.extproc.messages.received"] != "" {
		t.Errorf("Span: %v", span)
	}
	if f.processor.Streams.Load() != 0 {
		t.Error("A health check was taken for a stream")
	}
}

func TestThePhaseOfAMessageIsReadFromWhereItBegins(t *testing.T) {
	encoded := func(message proto.Message) []byte {
		data, _ := proto.Marshal(message)
		return data
	}
	// a flag before the phase, and a body after which nothing is read
	observed := encoded(&epb.ProcessingRequest{
		ObservabilityMode: true,
		Request:           &epb.ProcessingRequest_ResponseBody{ResponseBody: &epb.HttpBody{Body: make([]byte, 5000)}},
	})
	// Metadata of megabytes, written before the member that names the phase:
	// the member is found by passing over what comes before it.
	values := map[string]*structpb.Value{}
	for index := range 200 {
		values[fmt.Sprint("key-", index)] = structpb.NewStringValue(strings.Repeat("v", 10000))
	}
	large := encoded(&epb.ProcessingResponse{
		DynamicMetadata: &structpb.Struct{Fields: values},
		Response:        &epb.ProcessingResponse_StreamedImmediateResponse{StreamedImmediateResponse: &epb.StreamedImmediateResponse{}},
	})
	if len(large) < 1<<20 {
		t.Fatalf("the message of the test has %d bytes", len(large))
	}
	for name, c := range map[string]struct {
		head   []byte
		phases map[int32]string
		want   string
	}{
		"request headers":              {encoded(headersOf("/")), nil, "request_headers"},
		"a body, cut":                  {observed[:1024], nil, "response_body"},
		"an immediate answer":          {encoded(&epb.ProcessingResponse{Response: &epb.ProcessingResponse_ImmediateResponse{ImmediateResponse: &epb.ImmediateResponse{}}}), map[int32]string{}, "immediate_response"},
		"an answer to a phase":         {encoded(&epb.ProcessingResponse{Response: &epb.ProcessingResponse_ResponseTrailers{ResponseTrailers: &epb.TrailersResponse{}}}), map[int32]string{}, "response_trailers"},
		"a phase after a large member": {large, map[int32]string{}, "immediate_response"},
		"an empty message":             {nil, nil, ""},
		"not a message":                {[]byte{0xff, 0xff, 0xff, 0xff}, nil, ""},
		"no phase":                     {encoded(&epb.ProcessingRequest{ObservabilityMode: true}), nil, ""},
	} {
		phases := requestPhases
		if c.phases != nil {
			phases = responsePhases
		}
		if got := phaseOf(c.head, phases); got != c.want {
			t.Errorf("%s: phase %q, want %q", name, got, c.want)
		}
	}
}

func TestAMessageIsPutTogetherOnlyWhenItsStartDoesNotNameThePhase(t *testing.T) {
	f := inFront(t, "")
	counted := f.relay.describe(processMethod)
	asked := 0
	whole := func(message []byte) func() []byte {
		return func() []byte {
			asked++
			return message
		}
	}
	encoded := func(message proto.Message) []byte {
		data, _ := proto.Marshal(message)
		return data
	}
	head := func(message []byte) []byte { return message[:min(len(message), relay.HeadBytes)] }
	// a megabyte of body: the phase is in its first bytes
	body := encoded(&epb.ProcessingRequest{Request: &epb.ProcessingRequest_RequestBody{RequestBody: &epb.HttpBody{Body: make([]byte, 1<<20)}}})
	counted.Each(true, head(body), whole(body))
	// a short message without a phase: there is nothing more to look at
	flag := encoded(&epb.ProcessingRequest{ObservabilityMode: true})
	counted.Each(true, head(flag), whole(flag))
	if asked != 0 {
		t.Errorf("The whole message was asked for %d times", asked)
	}
	// the phase after metadata of megabytes: found, at the cost of the message
	values := map[string]*structpb.Value{}
	for index := range 200 {
		values[fmt.Sprint("key-", index)] = structpb.NewStringValue(strings.Repeat("v", 10000))
	}
	late := encoded(&epb.ProcessingResponse{
		DynamicMetadata: &structpb.Struct{Fields: values},
		Response:        &epb.ProcessingResponse_StreamedImmediateResponse{StreamedImmediateResponse: &epb.StreamedImmediateResponse{}},
	})
	counted.Each(false, head(late), whole(late))
	if asked != 1 {
		t.Errorf("The whole message was asked for %d times", asked)
	}
	found := map[string]string{}
	for _, kv := range counted.Done() {
		found[string(kv.Key)] = kv.Value.Emit()
	}
	if found["dh.extproc.phase.request_body"] != "1" || found["dh.extproc.immediate_response"] != "true" || found["dh.extproc.messages.received"] != "2" {
		t.Errorf("Counted: %v", found)
	}
}

func TestTheAttributesOfAnInterfaceInFrontOfAServer(t *testing.T) {
	decode := func(text string) func(any) error {
		return func(target any) error { return json.Unmarshal([]byte(text), target) }
	}
	for text, wrong := range map[string]string{
		`{"kind": "extproc", "port": 5051}`: "",
		`{"kind": "extproc", "port": 5051, "maxConcurrentStreams": 10, "gracefulShutdownTimeout": 5}`: "",
		`{"kind": "extproc"}`: "port is required",
		`{"kind": "extproc", "port": 5051, "type": "preprocessor"}`:                   "type does not apply in front of a server workload",
		`{"kind": "extproc", "port": 5051, "processingOptions": {"logStream": true}}`: "processingOptions does not apply",
	} {
		configuration, err := NewPassThroughConfiguration(decode(text))
		if (wrong == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), wrong)) {
			t.Errorf("%s: %v, want %q", text, err, wrong)
		}
		if err == nil && (configuration.Name != "extproc" || configuration.Port != 5051) {
			t.Errorf("%s: %+v", text, configuration)
		}
	}
}

func TestAStopWaitsForTheStreamsNoLongerThanItIsTold(t *testing.T) {
	f := inFront(t, `, "gracefulShutdownTimeout": 1`)
	stream, err := f.client.Process(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stream.Send(headersOf("/slow")) // nolint: errcheck
	if _, err := stream.Recv(); err != nil {
		t.Fatal(err)
	}
	// the stream stays open: the stop gives it the second it was told, of
	// the ten it has itself
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	began := time.Now()
	f.relay.Shutdown(ctx) // nolint: errcheck
	if elapsed := time.Since(began); elapsed < 900*time.Millisecond || elapsed > 3*time.Second {
		t.Errorf("The stop took %s", elapsed)
	}
	if _, err := stream.Recv(); err == nil {
		t.Error("The stream is still open after the stop")
	}
}
