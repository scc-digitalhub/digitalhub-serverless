// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/encoding"
	_ "google.golang.org/grpc/encoding/gzip"  // a client may compress with gzip, as servers accept by default
	_ "google.golang.org/grpc/encoding/proto" // the codec of the messages that are not relayed
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/serving"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
)

// HeadBytes is how much of a message an interface is shown without asking
// for the whole: where its first fields are.
const HeadBytes = headBytes

// headBytes is how much of the first message of a call an interface is
// shown by default: where the first fields of a request are.
const headBytes = 1024

// GRPCOptions configure a gRPC relay.
type GRPCOptions struct {
	// Kind and Name are the kind of the interface and its name in the
	// configuration.
	Kind string
	Name string
	// Address is where to listen, for example ":9000".
	Address  string
	Upstream core.GRPCUpstream
	Pipeline pipeline.Pipeline
	// Describe says what the interface knows of a call from its method,
	// "/package.Service/Method". It may be nil.
	Describe func(method string) GRPCCall
	// Services are those of the protocol of the interface. Calls of any
	// other are relayed all the same; the metrics have one name for them.
	Services []*grpc.ServiceDesc
	// MaxConcurrentStreams bounds the calls open on one connection of a
	// client; zero leaves the default of gRPC.
	MaxConcurrentStreams uint32
	Logger               *slog.Logger
	// MeterProvider defaults to the global one.
	MeterProvider metric.MeterProvider
}

// GRPCCall is what an interface wants of one call.
type GRPCCall struct {
	// Attributes are added to the span.
	Attributes []attribute.KeyValue
	// First is shown the first message the client sends, before the call is
	// opened on the workload: its first bytes or, with Whole, all of it. It
	// returns attributes for the span, and an error, with a gRPC status, to
	// refuse the call in place of the workload, which then hears nothing of
	// it. The message is relayed as it came. First must not keep the bytes.
	//
	// Nothing flows until that message is there: the workload does not hear
	// of the call, and the client gets no headers. It is for methods whose
	// client sends first, as every unary one does; a client that waits for
	// the headers of the workload before it sends would wait until the
	// timeout of the gateway, which bounds this wait like the rest of a call.
	First func(message []byte) ([]attribute.KeyValue, error)
	Whole bool
	// Limit bounds the message that is shown whole: a larger one is refused
	// with RESOURCE_EXHAUSTED. Zero means no bound. First is then shown the
	// first bytes of the message it is not shown whole, for the attributes
	// of the span alone: what it returns as an error is not looked at.
	Limit int
	// Each is shown every message of the call as it is relayed, the first
	// one included: its first bytes, and whole, which returns all of it.
	// fromClient says which way it goes. It is for a call that is a long
	// stream, whose messages say what happens on it. The two directions call
	// it at the same time, and it must not keep the bytes.
	//
	// A message comes in as many pieces as the connection delivered it in,
	// and whole copies them into one: it is for the message whose first
	// bytes did not say what the interface looks for, and costs the size
	// of the message when it is called.
	Each func(fromClient bool, head []byte, whole func() []byte)
	// Done is called once for every call, when it is over, however it
	// ended: also for one the gateway refused before it relayed anything,
	// for lack of capacity or because it is stopping. What it returns is
	// added to the span of a call that was relayed.
	Done func() []attribute.KeyValue
}

// GRPC is a running gRPC relay. Every call, of any service, is relayed to
// the workload frame by frame: the messages are not decoded, so the relay
// needs no definition of the services, and health, reflection and services
// it has never heard of reach the workload like the others.
type GRPC struct {
	opts     GRPCOptions
	server   *grpc.Server
	listener net.Listener
	// cutting is set when a shutdown stops waiting and closes the
	// connections: the calls that end then were not cancelled by a client
	cutting atomic.Bool
}

// NewGRPC returns a relay that is not listening yet.
func NewGRPC(opts GRPCOptions) (*GRPC, error) {
	if opts.Upstream == nil || opts.Upstream.Conn() == nil {
		return nil, fmt.Errorf("%s interface %q: the workload does not serve gRPC: set workload.grpc", opts.Kind, opts.Name)
	}
	if opts.Pipeline == nil {
		return nil, fmt.Errorf("%s interface %q: a pipeline is required", opts.Kind, opts.Name)
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	g := &GRPC{opts: opts}
	options, err := serving.GRPCMetrics(opts.MeterProvider, opts.Services...)
	if err != nil {
		return nil, err
	}
	options = append(options,
		grpc.UnknownServiceHandler(g.handle),
		grpc.ForceServerCodecV2(frameCodec{}),
		// the limits on the size of a message are the workload's to set
		grpc.MaxRecvMsgSize(math.MaxInt32),
		grpc.MaxSendMsgSize(math.MaxInt32),
	)
	if opts.MaxConcurrentStreams > 0 {
		options = append(options, grpc.MaxConcurrentStreams(opts.MaxConcurrentStreams))
	}
	g.server = grpc.NewServer(options...)
	return g, nil
}

// Start opens the port and serves in the background.
func (g *GRPC) Start() error {
	listener, err := net.Listen("tcp", g.opts.Address)
	if err != nil {
		return fmt.Errorf("%s interface %q: gRPC: %w", g.opts.Kind, g.opts.Name, err)
	}
	g.listener = listener
	go func() {
		if err := g.server.Serve(listener); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			g.opts.Logger.Error("interface stopped", "kind", g.opts.Kind, "name", g.opts.Name, "error", err.Error())
		}
	}()
	return nil
}

// Addr is the address the relay listens on, once started.
func (g *GRPC) Addr() string {
	if g.listener == nil {
		return ""
	}
	return g.listener.Addr().String()
}

// Shutdown stops accepting calls and waits for those in flight until ctx is
// done; then it closes the connections, which cancels them.
func (g *GRPC) Shutdown(ctx context.Context) error {
	stopped := make(chan struct{})
	go func() {
		g.server.GracefulStop()
		close(stopped)
	}()
	select {
	case <-stopped:
		return nil
	case <-ctx.Done():
		g.opts.Logger.Warn("interface did not shut down in time, closing its connections", "kind", g.opts.Kind, "name", g.opts.Name)
		g.cutting.Store(true)
		g.server.Stop()
		return ctx.Err()
	}
}

// frame is a message as it is on the wire, kept in the buffers it came in.
type frame struct {
	payload mem.BufferSlice
}

// frameCodec is a codec that does not decode: a message received is the
// bytes it came as, and a message sent is those same bytes. A message that
// is not a frame, of a service registered next to the relay, is left to the
// codec of protocol buffers.
type frameCodec struct{}

// protoCodec is the codec gRPC uses when none is forced.
func protoCodec() encoding.CodecV2 { return encoding.GetCodecV2("proto") }

var _ encoding.CodecV2 = frameCodec{}

func (frameCodec) Name() string { return "proto" }

func (frameCodec) Marshal(v any) (mem.BufferSlice, error) {
	message, isFrame := v.(*frame)
	if !isFrame {
		return protoCodec().Marshal(v)
	}
	// the reference taken when the message was received goes with it, and
	// gRPC frees it once the message is written
	payload := message.payload
	message.payload = nil
	return payload, nil
}

func (frameCodec) Unmarshal(data mem.BufferSlice, v any) error {
	message, isFrame := v.(*frame)
	if !isFrame {
		return protoCodec().Unmarshal(data, v)
	}
	data.Ref()
	message.payload = data
	return nil
}

// metadataCarrier reads and writes the trace context in gRPC metadata.
type metadataCarrier metadata.MD

func (c metadataCarrier) Get(key string) string {
	return strings.Join(metadata.MD(c).Get(key), ",")
}

func (c metadataCarrier) Set(key, value string) { metadata.MD(c).Set(key, value) }

func (c metadataCarrier) Keys() []string {
	keys := make([]string, 0, len(c))
	for key := range c {
		keys = append(keys, key)
	}
	return keys
}

// perConnection are the headers of a call that belong to one of its two
// connections and are written anew for the other: how the message is framed
// and compressed there, how long the call may take, which is carried as the
// deadline, and who the client program is.
var perConnection = map[string]bool{
	"content-type": true, "user-agent": true, "te": true,
	"grpc-timeout": true, "grpc-encoding": true, "grpc-accept-encoding": true, "grpc-message-type": true,
	"grpc-status": true, "grpc-message": true,
}

// forwarded returns the metadata of a call as it goes to the workload:
// everything the client sent, less what belongs to one HTTP/2 connection.
// The other grpc- keys are metadata like any other, tracing and retry
// information among them.
func forwarded(incoming metadata.MD) metadata.MD {
	outgoing := make(metadata.MD, len(incoming))
	for key, values := range incoming {
		if key == "" || key[0] == ':' || perConnection[key] {
			continue
		}
		outgoing[key] = values
	}
	return outgoing
}

// handle relays one call of any method.
func (g *GRPC) handle(_ any, downstream grpc.ServerStream) error {
	method, _ := grpc.MethodFromServerStream(downstream)
	incoming, _ := metadata.FromIncomingContext(downstream.Context())
	outgoing := forwarded(incoming)

	var described GRPCCall
	if g.opts.Describe != nil {
		described = g.opts.Describe(method)
	}
	service, name, _ := strings.Cut(strings.TrimPrefix(method, "/"), "/")
	call := pipeline.Call{
		Interface: g.opts.Kind, Name: g.opts.Name,
		Operation: strings.TrimPrefix(method, "/"),
		Attributes: append([]attribute.KeyValue{
			attribute.String("rpc.system", "grpc"),
			attribute.String("rpc.service", service),
			attribute.String("rpc.method", name),
		}, described.Attributes...),
		// the pipeline writes the context of its span here, and the
		// metadata carries it to the workload
		Carrier: metadataCarrier(outgoing),
	}
	// The messages are not text, and are not decoded: when the content of
	// calls is captured, what is said of them is their size.
	var sent, received *pipeline.Capture
	if capturer, can := g.opts.Pipeline.(pipeline.ContentCapturer); can {
		contentType := strings.Join(incoming.Get("content-type"), ",")
		sent = capturer.CaptureBody(pipeline.RequestBody, contentType, "")
		received = capturer.CaptureBody(pipeline.ResponseBody, contentType, "")
		call.RequestObserver, call.ResponseObserver = pipeline.Observers(sent), pipeline.Observers(received)
	}

	// answer is what the client gets when the call ends: the status of the
	// workload, as it gave it, or the gateway's own
	var answer error
	relayed := false
	err := g.opts.Pipeline.Stream(downstream.Context(), call, func(ctx context.Context) (int, error) {
		relayed = true
		code, relayErr := g.relay(ctx, method, incoming, outgoing, downstream, described, &answer, sent, received)
		span := trace.SpanFromContext(ctx)
		span.SetAttributes(attribute.Int("rpc.grpc.status_code", int(code)))
		if described.Done != nil {
			span.SetAttributes(described.Done()...)
		}
		// the codes that say the server failed, as the conventions list them
		switch code {
		case codes.Unknown, codes.DeadlineExceeded, codes.Unimplemented, codes.Internal, codes.Unavailable, codes.DataLoss:
			if relayErr == nil {
				span.SetStatus(otelcodes.Error, "")
			}
		}
		// the code is the status of the call in the access log
		return int(code), relayErr
	})
	if !relayed && described.Done != nil {
		// refused before it was relayed: the interface still hears of it
		described.Done()
	}
	if err == nil {
		return answer
	}
	if errors.Is(err, context.Canceled) && !g.cutting.Load() {
		return status.Error(codes.Canceled, "the client cancelled the call")
	}
	// the gateway answers for itself
	if reason := core.Reason(err); reason != "" {
		downstream.SetTrailer(metadata.Pairs(strings.ToLower(core.GatewayErrorHeader), reason))
	}
	return status.Error(core.GRPCCode(err), err.Error())
}

// relay opens the same call on the workload and copies the messages both
// ways until it ends. It returns the code the call ended with and, when the
// gateway and not the workload ended it, why.
func (g *GRPC) relay(ctx context.Context, method string, incoming, outgoing metadata.MD, downstream grpc.ServerStream,
	described GRPCCall, answer *error, sent, received *pipeline.Capture) (codes.Code, error) {
	ctx, cancel := context.WithCancel(metadata.NewOutgoingContext(ctx, outgoing))
	defer cancel()
	options := []grpc.CallOption{
		grpc.ForceCodecV2(frameCodec{}),
		grpc.MaxCallRecvMsgSize(math.MaxInt32),
		grpc.MaxCallSendMsgSize(math.MaxInt32),
	}
	// the workload sees the message format the client named
	if contentType := incoming.Get("content-type"); len(contentType) > 0 {
		if _, subtype, found := strings.Cut(contentType[0], "application/grpc+"); found && subtype != "" {
			options = append(options, grpc.CallContentSubtype(subtype))
		}
	}
	// the workload sees the authority the client named, as it sees the Host
	// of an HTTP request
	if authority := incoming.Get(":authority"); len(authority) > 0 && authority[0] != "" {
		options = append(options, grpc.CallAuthority(authority[0]))
	}

	// An interface that reads the first message does so before the workload
	// is asked: a call it refuses is one the workload never hears of.
	var (
		pending  *frame // the first message, read and not yet relayed
		finished bool   // the client ended its side without a message
	)
	if described.First != nil {
		// The wait for the message is part of the call: it ends with the
		// time the gateway gives a call, and not only when the client says.
		message := &frame{}
		read := make(chan error, 1)
		go func() { read <- downstream.RecvMsg(message) }()
		var err error
		select {
		case err = <-read:
		case <-ctx.Done():
			// the read ends when the call does; a message that came in
			// just now is not relayed
			go func() {
				if <-read == nil {
					message.payload.Free()
				}
			}()
			return g.ended(ctx, downstream, connectivity.Ready, true, status.FromContextError(ctx.Err()).Err(), answer)
		}
		switch {
		case errors.Is(err, io.EOF):
			finished = true
		case err != nil:
			return g.ended(ctx, downstream, connectivity.Ready, true, err, answer)
		default:
			size := message.payload.Len()
			if sent != nil {
				sent.Add(size)
			}
			if described.Whole && described.Limit > 0 && size > described.Limit {
				// what the call was about is still said, from where a
				// message begins
				attributes, _ := described.First(shown(message.payload, false))
				trace.SpanFromContext(ctx).SetAttributes(attributes...)
				message.payload.Free()
				*answer = status.Errorf(codes.ResourceExhausted, "the message is %d bytes, more than the %d that are read to check it", size, described.Limit)
				return codes.ResourceExhausted, nil
			}
			attributes, err := described.First(shown(message.payload, described.Whole))
			trace.SpanFromContext(ctx).SetAttributes(attributes...)
			if err != nil {
				message.payload.Free()
				*answer = err
				return status.Code(err), nil
			}
			if described.Each != nil {
				each(described, true, message.payload)
			}
			pending = message
		}
	}

	conn := g.opts.Upstream.Conn()
	upstream, err := conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, method, options...)
	if err != nil {
		if pending != nil {
			pending.payload.Free()
		}
		return g.ended(ctx, downstream, conn.GetState(), false, err, answer)
	}

	// requests: from the client to the workload
	requests := make(chan error, 1)
	go func() {
		message := pending
		for {
			if message == nil {
				if finished {
					requests <- io.EOF
					return
				}
				message = &frame{}
				if err := downstream.RecvMsg(message); err != nil {
					requests <- err // io.EOF when the client has sent everything
					return
				}
				if sent != nil {
					sent.Add(message.payload.Len())
				}
				if described.Each != nil {
					each(described, true, message.payload)
				}
			}
			if err := upstream.SendMsg(message); err != nil {
				if message.payload != nil {
					message.payload.Free()
				}
				// the reason is the status of the call, which the other
				// direction reads
				requests <- nil
				return
			}
			message = nil
		}
	}()

	// answers: from the workload to the client. What ends them is either the
	// end of the call at the workload, with its status, or the client, to
	// whom nothing more can be sent.
	type end struct {
		err error
		// ended: the call at the workload is over, and its trailers are there
		ended bool
	}
	answers := make(chan end, 1)
	headers := make(chan bool, 1)
	go func() {
		// the head of the answer goes to the client when the workload
		// sends it, which may be long before the first message
		head, err := upstream.Header()
		headers <- err == nil && head != nil
		if err == nil && head != nil {
			if err := downstream.SendHeader(head); err != nil {
				answers <- end{err: err}
				return
			}
		}
		for {
			message := &frame{}
			if err := upstream.RecvMsg(message); err != nil {
				answers <- end{err: err, ended: true} // io.EOF when the workload ended the call well
				return
			}
			if received != nil {
				received.Add(message.payload.Len())
			}
			if described.Each != nil {
				each(described, false, message.payload)
			}
			if err := downstream.SendMsg(message); err != nil {
				if message.payload != nil {
					message.payload.Free()
				}
				answers <- end{err: err}
				return
			}
		}
	}()

	for {
		select {
		case err := <-requests:
			switch {
			case err == nil:
			case errors.Is(err, io.EOF):
				upstream.CloseSend() // nolint: errcheck
			default:
				// the client went away, or broke the protocol: the
				// workload is told to stop
				cancel()
			}
			requests = nil
		case last := <-answers:
			if !last.ended {
				// The client could not be sent the answer: it is gone, or
				// its deadline passed. The call at the workload is still
				// open, and is cancelled when this returns; its trailers are
				// not there to read.
				return g.ended(ctx, downstream, connectivity.Ready, true, last.err, answer)
			}
			downstream.SetTrailer(upstream.Trailer())
			if errors.Is(last.err, io.EOF) {
				return codes.OK, nil
			}
			gotHeaders := false
			select {
			case gotHeaders = <-headers:
			default:
			}
			return g.ended(ctx, downstream, conn.GetState(), gotHeaders, last.err, answer)
		}
	}
}

// each shows a message to the interface: its first bytes, and the way to
// all of it.
func each(described GRPCCall, fromClient bool, payload mem.BufferSlice) {
	described.Each(fromClient, shown(payload, false), func() []byte { return shown(payload, true) })
}

// shown returns what an interface is shown of a message: all of it, or its
// first bytes. The bytes are those of the message when it came in one piece,
// and a copy otherwise; they are not to be kept.
func shown(payload mem.BufferSlice, whole bool) []byte {
	size := payload.Len()
	if !whole {
		size = min(size, headBytes)
	}
	if len(payload) > 0 && payload[0].Len() >= size {
		return payload[0].ReadOnlyData()[:size]
	}
	copied := make([]byte, size)
	payload.CopyTo(copied)
	return copied
}

// deadlineSlack is how long before its deadline, as this side counts it, the
// end of a call is taken for that deadline: the time a call takes to arrive,
// with room for a machine under load.
const deadlineSlack = 50 * time.Millisecond

// ended names the end of a call that did not end well: an answer of the
// workload, which is relayed as it is, or a failure of the gateway to reach
// it, which is the gateway's error.
func (g *GRPC) ended(ctx context.Context, downstream grpc.ServerStream, state connectivity.State, gotHeaders bool, err error, answer *error) (codes.Code, error) {
	code := status.Code(err)
	clientCtx := downstream.Context()
	// A deadline is carried to the workload, which may end the call a moment
	// before the timer of this side fires, and so may the client: whether a
	// deadline has passed is read from the clock, not from who said so first.
	now := time.Now()
	passed := func(ctx context.Context) bool {
		deadline, bounded := ctx.Deadline()
		return errors.Is(ctx.Err(), context.DeadlineExceeded) || (bounded && !now.Before(deadline))
	}
	// For its own deadline the client is ahead of this side. It counts the
	// time from when it sent the call, and this side from when the call
	// arrived: the client gives up, and cancels, that much before the
	// deadline passes here. A client that cancels so close to its deadline
	// was ended by it.
	gaveUp := func() bool {
		deadline, bounded := clientCtx.Deadline()
		return bounded && clientCtx.Err() != nil && !now.Before(deadline.Add(-deadlineSlack))
	}
	switch {
	case g.cutting.Load() && clientCtx.Err() != nil:
		// the gateway closed the connection when it stopped waiting
		return codes.Unavailable, core.ErrShutdown
	case passed(clientCtx), gaveUp():
		// the deadline of the client itself: not a failure of the gateway
		*answer = status.Error(codes.DeadlineExceeded, context.DeadlineExceeded.Error())
		return codes.DeadlineExceeded, nil
	case clientCtx.Err() != nil:
		// the client cancelled
		*answer = status.FromContextError(clientCtx.Err()).Err()
		return codes.Canceled, context.Canceled
	case passed(ctx):
		// the deadline the gateway gives every call
		return codes.DeadlineExceeded, core.ErrTimeout
	case code == codes.Unavailable && !gotHeaders && state != connectivity.Ready:
		// no connection to the workload: nothing of this came from it
		return codes.Unavailable, fmt.Errorf("%w: %s", core.ErrUpstream, status.Convert(err).Message())
	}
	*answer = err
	return code, nil
}
