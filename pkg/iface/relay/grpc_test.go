// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package relay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection"
	reflectionpb "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
)

// grpcUpstream is a workload that serves gRPC on a connection.
type grpcUpstream struct{ conn *grpc.ClientConn }

func (u grpcUpstream) Invoke(context.Context, *core.Event) (*core.Response, error) {
	return nil, core.ErrUnsupported
}
func (u grpcUpstream) Ready(context.Context) error { return nil }
func (u grpcUpstream) Close(context.Context) error { return nil }
func (u grpcUpstream) Conn() *grpc.ClientConn      { return u.conn }

// echo is what the test server of any method saw.
type echo struct {
	calls     atomic.Int32
	cancelled chan struct{}
	deadline  atomic.Int64 // milliseconds the call had left
	metadata  atomic.Value // metadata.MD
}

// serve answers every method of the service test.Echo, on raw frames:
//
//	Unary, Stream   each message comes back as it was sent
//	Fail            a status with a message and details
//	Slow            waits for the end of the call
//	Early           sends its headers, then waits for a message
func (e *echo) serve(_ any, stream grpc.ServerStream) error {
	e.calls.Add(1)
	method, _ := grpc.MethodFromServerStream(stream)
	incoming, _ := metadata.FromIncomingContext(stream.Context())
	e.metadata.Store(incoming)
	if deadline, has := stream.Context().Deadline(); has {
		e.deadline.Store(time.Until(deadline).Milliseconds())
	}
	stream.SetHeader(metadata.Pairs("x-method", method, "x-seen", strings.Join(incoming.Get("x-custom"), "+"))) // nolint: errcheck
	stream.SetTrailer(metadata.Pairs("x-trailer", "after", "x-payload-bin", "\x00\x01\xff"))
	switch method {
	case "/test.Echo/Fail":
		failure, _ := status.New(codes.FailedPrecondition, "the model is not loaded").WithDetails(wrapperspb.String("a detail"))
		return failure.Err()
	case "/test.Echo/Slow":
		<-stream.Context().Done()
		select {
		case e.cancelled <- struct{}{}:
		default:
		}
		return status.FromContextError(stream.Context().Err()).Err()
	case "/test.Echo/Early":
		stream.SendHeader(nil) // nolint: errcheck
	}
	for {
		message := &frame{}
		if err := stream.RecvMsg(message); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if err := stream.SendMsg(message); err != nil {
			return err
		}
	}
}

type grpcSetup struct {
	conn   *grpc.ClientConn // through the relay
	direct *grpc.ClientConn
	echo   *echo
	spans  *tracetest.SpanRecorder
	relay  *GRPC
}

func relayGRPC(t *testing.T, change func(*GRPCOptions, *pipeline.Options)) *grpcSetup {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	seen := &echo{cancelled: make(chan struct{}, 1)}
	backend := grpc.NewServer(grpc.UnknownServiceHandler(seen.serve), grpc.ForceServerCodecV2(frameCodec{}), grpc.MaxRecvMsgSize(64<<20))
	healthServer := health.NewServer()
	healthpb.RegisterHealthServer(backend, healthServer)
	reflection.Register(backend)
	go backend.Serve(listener) // nolint: errcheck
	t.Cleanup(backend.Stop)
	return relayGRPCTo(t, listener.Addr().String(), seen, change)
}

func dial(t *testing.T, address string) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient("passthrough:///"+address, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(64<<20)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func relayGRPCTo(t *testing.T, address string, seen *echo, change func(*GRPCOptions, *pipeline.Options)) *grpcSetup {
	t.Helper()
	direct := dial(t, address)
	workload := grpcUpstream{conn: dial(t, address)}
	spans := tracetest.NewSpanRecorder()
	pipelineOptions := pipeline.Options{QueueTimeout: time.Second, TracerProvider: sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))}
	options := GRPCOptions{Kind: "openinference", Name: "models", Address: "127.0.0.1:0", Upstream: workload}
	if change != nil {
		change(&options, &pipelineOptions)
	}
	gateway, err := pipeline.New(workload, pipelineOptions)
	if err != nil {
		t.Fatal(err)
	}
	calls := &counted{Pipeline: gateway}
	callsOf.Store(spans, calls)
	options.Pipeline = calls
	relay, err := NewGRPC(options)
	if err != nil {
		t.Fatal(err)
	}
	if err := relay.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		relay.Shutdown(ctx) // nolint: errcheck
	})
	return &grpcSetup{conn: dial(t, relay.Addr()), direct: direct, echo: seen, spans: spans, relay: relay}
}

func payload(data []byte) *frame {
	return &frame{payload: mem.BufferSlice{mem.SliceBuffer(data)}}
}

// invoke makes a unary call on raw frames and returns the answer with the
// headers and trailers.
func invoke(conn *grpc.ClientConn, ctx context.Context, method string, request []byte, options ...grpc.CallOption) (answer []byte, header, trailer metadata.MD, err error) {
	reply := &frame{}
	options = append(options, grpc.ForceCodecV2(frameCodec{}), grpc.Header(&header), grpc.Trailer(&trailer))
	err = conn.Invoke(ctx, method, payload(request), reply, options...)
	if reply.payload != nil {
		answer = reply.payload.Materialize()
	}
	return answer, header, trailer, err
}

func TestACallIsRelayedFrameByFrame(t *testing.T) {
	s := relayGRPC(t, nil)
	ctx := metadata.AppendToOutgoingContext(context.Background(), "x-custom", "one", "x-custom", "two", "authorization", "Bearer k", "x-data-bin", "\x00\x7f\xff")
	for _, size := range []int{0, 1, 100, 6 << 20} {
		message := bytes.Repeat([]byte{0x0a, 0xff, 0x00}, size/3+1)[:size]
		answer, header, trailer, err := invoke(s.conn, ctx, "/test.Echo/Unary", message)
		directAnswer, directHeader, directTrailer, directErr := invoke(s.direct, ctx, "/test.Echo/Unary", message)
		if err != nil || directErr != nil || !bytes.Equal(answer, message) || !bytes.Equal(answer, directAnswer) {
			t.Fatalf("%d bytes: %v, %d bytes back", size, err, len(answer))
		}
		for _, name := range []string{"x-method", "x-seen"} {
			if fmt.Sprint(header.Get(name)) != fmt.Sprint(directHeader.Get(name)) || len(header.Get(name)) == 0 {
				t.Errorf("Header %s: %v through the gateway, %v directly", name, header.Get(name), directHeader.Get(name))
			}
		}
		for _, name := range []string{"x-trailer", "x-payload-bin"} {
			if fmt.Sprint(trailer.Get(name)) != fmt.Sprint(directTrailer.Get(name)) || len(trailer.Get(name)) == 0 {
				t.Errorf("Trailer %s: %v through the gateway, %v directly", name, trailer.Get(name), directTrailer.Get(name))
			}
		}
		if len(trailer.Get(strings.ToLower(core.GatewayErrorHeader))) != 0 {
			t.Error("An answer of the workload carries the error trailer of the gateway")
		}
	}
	if _, _, _, err := invoke(s.conn, ctx, "/test.Echo/Unary", []byte("last")); err != nil {
		t.Fatal(err)
	}
	seen := s.echo.metadata.Load().(metadata.MD)
	if fmt.Sprint(seen.Get("x-custom")) != "[one two]" || fmt.Sprint(seen.Get("authorization")) != "[Bearer k]" || fmt.Sprint(seen.Get("x-data-bin")) != "[\x00\x7f\xff]" {
		t.Errorf("Metadata at the workload: %v", seen)
	}
	if got := seen.Get("traceparent"); len(got) != 1 || !strings.HasPrefix(got[0], "00-") {
		t.Errorf("No trace context reached the workload: %v", seen)
	}
	span := attributesOf(t, s.spans)
	if span["name"] != "test.Echo/Unary" || span["rpc.system"] != "grpc" || span["rpc.service"] != "test.Echo" || span["rpc.method"] != "Unary" ||
		span["rpc.grpc.status_code"] != "0" || span["dh.interface"] != "openinference" || span["status"] != "Unset" {
		t.Errorf("Span: %v", span)
	}
}

func TestTheStatusOfTheWorkloadIsRelayedAsItIs(t *testing.T) {
	s := relayGRPC(t, nil)
	_, _, trailer, err := invoke(s.conn, context.Background(), "/test.Echo/Fail", []byte("x"))
	_, _, _, directErr := invoke(s.direct, context.Background(), "/test.Echo/Fail", []byte("x"))
	got, direct := status.Convert(err), status.Convert(directErr)
	if got.Code() != codes.FailedPrecondition || got.Message() != direct.Message() || len(got.Details()) != 1 || fmt.Sprint(got.Details()) != fmt.Sprint(direct.Details()) {
		t.Errorf("Through the gateway %v %v, directly %v %v", got, got.Details(), direct, direct.Details())
	}
	if fmt.Sprint(trailer.Get("x-trailer")) != "[after]" || len(trailer.Get(strings.ToLower(core.GatewayErrorHeader))) != 0 {
		t.Errorf("Trailers: %v", trailer)
	}
	span := attributesOf(t, s.spans)
	if span["rpc.grpc.status_code"] != "9" || span["dh.gateway.error"] != "" || span["status"] != "Unset" {
		t.Errorf("Span: %v", span)
	}
}

func TestAStreamIsRelayedMessageByMessage(t *testing.T) {
	s := relayGRPC(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := s.conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, "/test.Echo/Early", grpc.ForceCodecV2(frameCodec{}))
	if err != nil {
		t.Fatal(err)
	}
	// the head of the answer comes when the workload sends it, before any message
	gotHeader := make(chan metadata.MD, 1)
	go func() {
		header, _ := stream.Header()
		gotHeader <- header
	}()
	select {
	case header := <-gotHeader:
		if fmt.Sprint(header.Get("x-method")) != "[/test.Echo/Early]" {
			t.Errorf("Header: %v", header)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("The head of the answer waits for a message")
	}
	// each message comes back before the next one is sent
	for index := range 20 {
		sent := fmt.Appendf(nil, "message %d", index)
		if err := stream.SendMsg(payload(sent)); err != nil {
			t.Fatal(err)
		}
		reply := &frame{}
		if err := stream.RecvMsg(reply); err != nil {
			t.Fatal(err)
		}
		if got := reply.payload.Materialize(); !bytes.Equal(got, sent) {
			t.Fatalf("Got %q for %q", got, sent)
		}
	}
	stream.CloseSend() // nolint: errcheck
	if err := stream.RecvMsg(&frame{}); !errors.Is(err, io.EOF) {
		t.Errorf("The stream ended with %v", err)
	}
	if fmt.Sprint(stream.Trailer().Get("x-trailer")) != "[after]" {
		t.Errorf("Trailers: %v", stream.Trailer())
	}
}

func TestTheDeadlineOfTheClientIsTheWorkloads(t *testing.T) {
	s := relayGRPC(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	began := time.Now()
	_, _, _, err := invoke(s.conn, ctx, "/test.Echo/Slow", []byte("x"))
	if status.Code(err) != codes.DeadlineExceeded || time.Since(began) > 2*time.Second {
		t.Errorf("Got %v after %s", err, time.Since(began))
	}
	if left := s.echo.deadline.Load(); left < 100 || left > 300 {
		t.Errorf("The workload had %d ms left of the 300 of the client", left)
	}
	select {
	case <-s.echo.cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("The workload was not told that the call is over")
	}
	// the deadline of a client is not an error of the gateway
	span := attributesOf(t, s.spans)
	if span["dh.gateway.error"] != "" || span["rpc.grpc.status_code"] != "4" {
		t.Errorf("Span: %v", span)
	}

	// a client that cancels
	ctx, cancel = context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	_, _, _, err = invoke(s.conn, ctx, "/test.Echo/Slow", []byte("x"))
	if status.Code(err) != codes.Canceled {
		t.Errorf("Got %v", err)
	}
	select {
	case <-s.echo.cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("The workload goes on for a client that cancelled")
	}
}

func TestTheGatewaysOwnErrorsOverGRPC(t *testing.T) {
	// a workload that is not there
	listener, _ := net.Listen("tcp", "127.0.0.1:0")
	gone := listener.Addr().String()
	listener.Close()
	s := relayGRPCTo(t, gone, &echo{}, nil)
	_, _, trailer, err := invoke(s.conn, context.Background(), "/test.Echo/Unary", []byte("x"))
	if status.Code(err) != codes.Unavailable || fmt.Sprint(trailer.Get("x-dh-gateway-error")) != "[upstream]" {
		t.Errorf("Got %v with %v", err, trailer)
	}
	span := attributesOf(t, s.spans)
	if span["dh.gateway.error"] != "upstream" || span["status"] != "Error" {
		t.Errorf("Span: %v", span)
	}

	// the limits of the pipeline
	s = relayGRPC(t, func(_ *GRPCOptions, options *pipeline.Options) {
		options.MaxInFlight, options.QueueTimeout, options.Timeout = 1, 50*time.Millisecond, 400*time.Millisecond
	})
	slow := make(chan error, 1)
	var slowTrailer metadata.MD
	go func() {
		_, _, trailer, err := invoke(s.conn, context.Background(), "/test.Echo/Slow", []byte("x"))
		slowTrailer = trailer
		slow <- err
	}()
	for s.echo.calls.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	_, _, trailer, err = invoke(s.conn, context.Background(), "/test.Echo/Unary", []byte("x"))
	if status.Code(err) != codes.ResourceExhausted || fmt.Sprint(trailer.Get("x-dh-gateway-error")) != "[busy]" {
		t.Errorf("The second call: %v with %v", err, trailer)
	}
	if err := <-slow; status.Code(err) != codes.DeadlineExceeded || fmt.Sprint(slowTrailer.Get("x-dh-gateway-error")) != "[timeout]" {
		t.Errorf("The slow call: %v with %v", err, slowTrailer)
	}
}

func TestAnInterfaceReadsTheFirstMessage(t *testing.T) {
	var shown atomic.Value
	s := relayGRPC(t, func(options *GRPCOptions, _ *pipeline.Options) {
		options.Describe = func(method string) GRPCCall {
			return GRPCCall{
				Attributes: []attribute.KeyValue{attribute.String("test.method", method)},
				Whole:      strings.HasSuffix(method, "/Stream"),
				First: func(message []byte) ([]attribute.KeyValue, error) {
					shown.Store(len(message))
					if bytes.HasPrefix(message, []byte("refuse")) {
						return nil, status.Error(codes.InvalidArgument, "the tensor has the wrong shape")
					}
					return []attribute.KeyValue{attribute.String("test.model", string(message[:5]))}, nil
				},
			}
		}
	})
	large := append([]byte("model and then the tensors"), make([]byte, 1<<20)...)
	answer, _, _, err := invoke(s.conn, context.Background(), "/test.Echo/Unary", large)
	if err != nil || !bytes.Equal(answer, large) {
		t.Fatalf("Got %v, %d bytes", err, len(answer))
	}
	// only the beginning of a message is copied for the interface
	if shown.Load() != headBytes {
		t.Errorf("The interface was shown %v bytes", shown.Load())
	}
	span := attributesOf(t, s.spans)
	if span["test.model"] != "model" || span["test.method"] != "/test.Echo/Unary" {
		t.Errorf("Span: %v", span)
	}
	// unless it asks for the whole
	if _, _, _, err := invoke(s.conn, context.Background(), "/test.Echo/Stream", large); err != nil || shown.Load() != len(large) {
		t.Errorf("Got %v; the interface was shown %v bytes", err, shown.Load())
	}

	// a call the interface refuses never reaches the workload: not its
	// message, and not the call either
	calls := s.echo.calls.Load()
	_, _, _, err = invoke(s.conn, context.Background(), "/test.Echo/Unary", []byte("refuse this"))
	if status.Code(err) != codes.InvalidArgument || status.Convert(err).Message() != "the tensor has the wrong shape" {
		t.Errorf("Got %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if s.echo.calls.Load() != calls {
		t.Error("The workload was asked about a call the interface refused")
	}
	span = attributesOf(t, s.spans)
	if span["rpc.grpc.status_code"] != "3" || span["dh.gateway.error"] != "" {
		t.Errorf("Span of the refused call: %v", span)
	}
}

func TestHealthReflectionAndCompressionPassThrough(t *testing.T) {
	s := relayGRPC(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// the health service of the workload, with its own messages
	answer, err := healthpb.NewHealthClient(s.conn).Check(ctx, &healthpb.HealthCheckRequest{})
	if err != nil || answer.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Errorf("Health: %v, %v", answer, err)
	}

	// reflection, a stream in both directions, lists the services of the workload
	stream, err := reflectionpb.NewServerReflectionClient(s.conn).ServerReflectionInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stream.Send(&reflectionpb.ServerReflectionRequest{MessageRequest: &reflectionpb.ServerReflectionRequest_ListServices{}}) // nolint: errcheck
	listed, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	var services []string
	for _, service := range listed.GetListServicesResponse().GetService() {
		services = append(services, service.GetName())
	}
	if !strings.Contains(strings.Join(services, " "), "grpc.health.v1.Health") {
		t.Errorf("Services: %v", services)
	}
	stream.CloseSend() // nolint: errcheck

	// a compressed call
	message := bytes.Repeat([]byte("compress me "), 10000)
	echoed, _, _, err := invoke(s.conn, ctx, "/test.Echo/Unary", message, grpc.UseCompressor(gzip.Name))
	if err != nil || !bytes.Equal(echoed, message) {
		t.Errorf("Compressed: %v, %d bytes", err, len(echoed))
	}

	// a method the workload does not have is the workload's to refuse
	_, err = healthpb.NewHealthClient(s.conn).List(ctx, &healthpb.HealthListRequest{})
	_, directErr := healthpb.NewHealthClient(s.direct).List(ctx, &healthpb.HealthListRequest{})
	if status.Code(err) != status.Code(directErr) {
		t.Errorf("Through the gateway %v, directly %v", err, directErr)
	}
}

func TestTheMessagesOfACallAreCountedNotKept(t *testing.T) {
	s := relayGRPC(t, func(_ *GRPCOptions, options *pipeline.Options) { options.ContentCapture = true })
	message := []byte("a tensor, or anything else: it is not text")
	if _, _, _, err := invoke(s.conn, context.Background(), "/test.Echo/Unary", message); err != nil {
		t.Fatal(err)
	}
	span := attributesOf(t, s.spans)
	size := fmt.Sprint(len(message))
	if span["dh.request.body.size"] != size || span["dh.response.body.size"] != size ||
		span["dh.request.body.omitted"] != "binary" || span["dh.response.body.omitted"] != "binary" || span["dh.request.body"] != "" {
		t.Errorf("Span: %v", span)
	}
}

func TestAMessageShownWholeHasALimit(t *testing.T) {
	var shownBytes atomic.Int64
	s := relayGRPC(t, func(options *GRPCOptions, _ *pipeline.Options) {
		options.Describe = func(string) GRPCCall {
			return GRPCCall{Whole: true, Limit: 1 << 20, First: func(message []byte) ([]attribute.KeyValue, error) {
				shownBytes.Store(int64(len(message)))
				return []attribute.KeyValue{attribute.String("test.model", string(message[:5]))}, nil
			}}
		}
	})
	calls := s.echo.calls.Load()
	_, _, _, err := invoke(s.conn, context.Background(), "/test.Echo/Unary", append([]byte("model"), make([]byte, 1<<20)...))
	// of a message over the limit the interface is shown the beginning,
	// to say what the call was about
	if status.Code(err) != codes.ResourceExhausted || shownBytes.Load() != headBytes || s.echo.calls.Load() != calls {
		t.Errorf("Over the limit: %v, %d bytes shown, %d calls", err, shownBytes.Load(), s.echo.calls.Load()-calls)
	}
	if span := attributesOf(t, s.spans); span["test.model"] != "model" || span["rpc.grpc.status_code"] != "8" {
		t.Errorf("Span of a call refused for its size: %v", span)
	}
	if _, _, _, err := invoke(s.conn, context.Background(), "/test.Echo/Unary", make([]byte, 1<<20)); err != nil || shownBytes.Load() != 1<<20 {
		t.Errorf("At the limit: %v, %d bytes shown", err, shownBytes.Load())
	}
	// a client that ends its side without a message is relayed as such
	stream, err := s.conn.NewStream(context.Background(), &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, "/test.Echo/Stream", grpc.ForceCodecV2(frameCodec{}))
	if err != nil {
		t.Fatal(err)
	}
	stream.CloseSend() // nolint: errcheck
	if err := stream.RecvMsg(&frame{}); !errors.Is(err, io.EOF) {
		t.Errorf("A call without a message ended with %v", err)
	}
}

func TestEveryMessageOfAStreamIsShown(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	first := 0
	s := relayGRPC(t, func(options *GRPCOptions, _ *pipeline.Options) {
		options.Describe = func(method string) GRPCCall {
			fromClient, fromWorkload := 0, 0
			return GRPCCall{
				// with a first message that is read as well: it is shown once
				First: func([]byte) ([]attribute.KeyValue, error) {
					mu.Lock()
					first++
					mu.Unlock()
					return nil, nil
				},
				Each: func(sent bool, head []byte, _ func() []byte) {
					mu.Lock()
					defer mu.Unlock()
					if sent {
						fromClient++
						seen = append(seen, "client "+string(head[:min(len(head), 9)]))
					} else {
						fromWorkload++
						seen = append(seen, fmt.Sprintf("workload %d bytes", len(head)))
					}
				},
				Done: func() []attribute.KeyValue {
					mu.Lock()
					defer mu.Unlock()
					return []attribute.KeyValue{attribute.Int("test.from_client", fromClient), attribute.Int("test.from_workload", fromWorkload)}
				},
			}
		}
	})
	stream, err := s.conn.NewStream(context.Background(), &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, "/test.Echo/Stream", grpc.ForceCodecV2(frameCodec{}))
	if err != nil {
		t.Fatal(err)
	}
	for index := range 3 {
		// a long message: only where it begins is shown
		message := append(fmt.Appendf(nil, "message %d", index), make([]byte, 4096)...)
		if err := stream.SendMsg(payload(message)); err != nil {
			t.Fatal(err)
		}
		if err := stream.RecvMsg(&frame{}); err != nil {
			t.Fatal(err)
		}
	}
	stream.CloseSend() // nolint: errcheck
	if err := stream.RecvMsg(&frame{}); !errors.Is(err, io.EOF) {
		t.Fatalf("The stream ended with %v", err)
	}
	span := attributesOf(t, s.spans)
	if span["test.from_client"] != "3" || span["test.from_workload"] != "3" {
		t.Errorf("Span: %v", span)
	}
	mu.Lock()
	defer mu.Unlock()
	sort.Strings(seen)
	want := fmt.Sprintf("[client message 0 client message 1 client message 2 workload %[1]d bytes workload %[1]d bytes workload %[1]d bytes]", headBytes)
	if fmt.Sprint(seen) != want || first != 1 {
		t.Errorf("Shown: %v; the first message %d times", seen, first)
	}
}

func TestACallThatIsRefusedIsHeardOfToo(t *testing.T) {
	var opened, done atomic.Int32
	var whole atomic.Int64
	s := relayGRPC(t, func(options *GRPCOptions, limits *pipeline.Options) {
		limits.MaxInFlight, limits.QueueTimeout, limits.Timeout = 1, 50*time.Millisecond, 400*time.Millisecond
		options.Describe = func(string) GRPCCall {
			opened.Add(1)
			return GRPCCall{
				// the whole of a message, for the one whose first bytes
				// do not say what is looked for
				Each: func(fromClient bool, head []byte, all func() []byte) {
					if fromClient {
						whole.Store(int64(len(head))<<32 | int64(len(all())))
					}
				},
				Done: func() []attribute.KeyValue {
					done.Add(1)
					return nil
				},
			}
		}
	})
	slow := make(chan error, 1)
	go func() {
		_, _, _, err := invoke(s.conn, context.Background(), "/test.Echo/Slow", make([]byte, 5000))
		slow <- err
	}()
	for s.echo.calls.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	// no room for a second call: the gateway refuses it, and the interface
	// that described it is told that it is over, as for any other
	if _, _, _, err := invoke(s.conn, context.Background(), "/test.Echo/Unary", []byte("x")); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("The second call: %v", err)
	}
	if opened.Load() != 2 || done.Load() != 1 {
		t.Errorf("After the refusal: %d calls described, %d ended", opened.Load(), done.Load())
	}
	<-slow
	deadline := time.Now().Add(2 * time.Second)
	for done.Load() != 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if shown := whole.Load(); done.Load() != 2 || shown>>32 != headBytes || shown&0xffffffff != 5000 {
		t.Errorf("%d calls ended; the interface was shown %d bytes first and %d in all, of a message of 5000", done.Load(), shown>>32, shown&0xffffffff)
	}
}

func TestTheWaitForTheFirstMessageIsPartOfTheCall(t *testing.T) {
	s := relayGRPC(t, func(options *GRPCOptions, limits *pipeline.Options) {
		limits.Timeout = 200 * time.Millisecond
		options.Describe = func(string) GRPCCall {
			return GRPCCall{First: func([]byte) ([]attribute.KeyValue, error) { return nil, nil }}
		}
	})
	// a client with all the time in the world that opens a call and sends
	// nothing: the gateway ends the call at its own timeout
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	began := time.Now()
	stream, err := s.conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, "/test.Echo/Stream", grpc.ForceCodecV2(frameCodec{}))
	if err != nil {
		t.Fatal(err)
	}
	err = stream.RecvMsg(&frame{})
	if status.Code(err) != codes.DeadlineExceeded || fmt.Sprint(stream.Trailer().Get("x-dh-gateway-error")) != "[timeout]" {
		t.Errorf("A call without a first message ended with %v and %v", err, stream.Trailer())
	}
	if elapsed := time.Since(began); elapsed > 2*time.Second {
		t.Errorf("The call ended after %s, with a timeout of 200 ms", elapsed)
	}
	if s.echo.calls.Load() != 0 {
		t.Error("The workload was asked about a call that never had a message")
	}
	if span := attributesOf(t, s.spans); span["dh.gateway.error"] != "timeout" {
		t.Errorf("Span: %v", span)
	}

	// a message that comes in time is relayed as before
	if answer, _, _, err := invoke(s.conn, context.Background(), "/test.Echo/Unary", []byte("in time")); err != nil || string(answer) != "in time" {
		t.Errorf("Got %q, %v", answer, err)
	}
}

func TestTheWorkloadSeesTheAuthorityAndTheMetadataOfTheClient(t *testing.T) {
	s := relayGRPC(t, nil)
	named, err := grpc.NewClient("passthrough:///"+s.relay.Addr(), grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithAuthority("models.example:9000"))
	if err != nil {
		t.Fatal(err)
	}
	defer named.Close()
	ctx := metadata.AppendToOutgoingContext(context.Background(), "grpc-trace-bin", "\x00\x01\x02", "grpc-previous-rpc-attempts", "2", "x-custom", "v")
	if _, _, _, err := invoke(named, ctx, "/test.Echo/Unary", []byte("x")); err != nil {
		t.Fatal(err)
	}
	seen := s.echo.metadata.Load().(metadata.MD)
	if fmt.Sprint(seen.Get(":authority")) != "[models.example:9000]" {
		t.Errorf("Authority at the workload: %v", seen.Get(":authority"))
	}
	if fmt.Sprint(seen.Get("grpc-trace-bin")) != "[\x00\x01\x02]" || fmt.Sprint(seen.Get("grpc-previous-rpc-attempts")) != "[2]" || fmt.Sprint(seen.Get("x-custom")) != "[v]" {
		t.Errorf("Metadata at the workload: %v", seen)
	}
	// what belongs to a connection is that of the gateway's, once
	if len(seen.Get("grpc-accept-encoding")) > 1 || len(seen.Get("content-type")) != 1 {
		t.Errorf("Headers of the connection at the workload: %v", seen)
	}
}

func TestAShutdownThatCutsACallIsNotAClientThatCancelled(t *testing.T) {
	s := relayGRPC(t, nil)
	failed := make(chan error, 1)
	var trailer metadata.MD
	go func() {
		_, _, got, err := invoke(s.conn, context.Background(), "/test.Echo/Slow", []byte("x"))
		trailer = got
		failed <- err
	}()
	for s.echo.calls.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	s.relay.Shutdown(ctx) // nolint: errcheck
	if err := <-failed; status.Code(err) != codes.Unavailable {
		t.Errorf("The client got %v with %v", err, trailer)
	}
	span := attributesOf(t, s.spans)
	if span["dh.gateway.error"] != "shutdown" {
		t.Errorf("Span: %v", span)
	}
}

func TestAGRPCRelayNeedsAWorkloadThatServesGRPC(t *testing.T) {
	if _, err := NewGRPC(GRPCOptions{Kind: "openinference", Name: "models", Upstream: grpcUpstream{}}); err == nil || !strings.Contains(err.Error(), "workload.grpc") {
		t.Errorf("Got %v", err)
	}
}

func TestInventedMethodsAreOneTimeSeries(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	// nothing listens there: the calls end as UNAVAILABLE, not UNIMPLEMENTED
	s := relayGRPCTo(t, "127.0.0.1:1", &echo{}, func(o *GRPCOptions, _ *pipeline.Options) {
		o.MeterProvider = sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		o.Services = []*grpc.ServiceDesc{{ServiceName: "test.Echo", Methods: []grpc.MethodDesc{{MethodName: "Unary"}}}}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	methods := []string{"/test.Echo/Unary", "/grpc.health.v1.Health/Check"}
	for index := range 20 {
		methods = append(methods, fmt.Sprintf("/test.Echo/Invented%d", index))
	}
	for _, method := range methods {
		if _, _, _, err := invoke(s.conn, ctx, method, []byte("x")); status.Code(err) != codes.Unavailable {
			t.Fatalf("%s: %v", method, err)
		}
	}
	s.relay.server.GracefulStop() // the calls are recorded when they are over
	var collected metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &collected); err != nil {
		t.Fatal(err)
	}
	recorded := map[string]uint64{}
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			if data, is := m.Data.(metricdata.Histogram[float64]); is && m.Name == "rpc.server.duration" {
				for _, point := range data.DataPoints {
					method, _ := point.Attributes.Value("rpc.method")
					recorded[method.AsString()] += point.Count
				}
			}
		}
	}
	if len(recorded) != 3 || recorded["Unary"] != 1 || recorded["Check"] != 1 || recorded["_OTHER"] != 20 {
		t.Errorf("The calls by method: %v", recorded)
	}
}
