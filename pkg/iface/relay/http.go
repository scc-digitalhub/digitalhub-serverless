// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package relay is the stream path of the interfaces: it relays a protocol to
// a workload that already serves it, and adds the common functions of the
// pipeline without building events. The gateway reads of a relayed call only
// what its telemetry needs, changes nothing and answers no route itself.
// See docs/design/serverless-gateway.md, section 6.6.3.
package relay

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
)

// StatusClientClosed is the status recorded, and never sent, for a request
// whose client went away before the answer.
const StatusClientClosed = 499

// HTTPOptions configure an HTTP relay.
type HTTPOptions struct {
	// Kind and Name are the kind of the interface and its name in the
	// configuration.
	Kind string
	Name string
	// Address is where to listen, for example ":8080".
	Address  string
	Upstream core.HTTPUpstream
	Pipeline pipeline.Pipeline
	// MaxBodySize bounds a request body, which is counted as it is relayed
	// and never held; zero means no bound.
	MaxBodySize int64
	// Describe says what the interface knows of a request before it is
	// relayed. Without it the operation of a call is its method.
	Describe func(request *http.Request) Exchange
	// WriteError writes the answer to a request that the gateway itself
	// fails. The status line and the X-DH-Gateway-Error header are its to
	// write. Without it the answer has no body.
	WriteError func(w http.ResponseWriter, status int, reason, message string)
	// ObserveWebSocket reads the frames of a connection that was upgraded
	// to WebSocket as they pass, to count its messages and their bytes, on
	// the span of the connection and in the metrics. The frames are relayed
	// as they are either way; without it the bytes are not looked at.
	ObserveWebSocket bool
	Logger           *slog.Logger
	// MeterProvider defaults to the global one.
	MeterProvider metric.MeterProvider
}

// Exchange is what an interface knows of one request and wants to learn from
// its relay.
type Exchange struct {
	// Operation names the span and labels the metrics: a route, not a path.
	Operation string
	// Attributes are added to the span.
	Attributes []attribute.KeyValue
	// Before is called before the request is relayed, for an interface
	// that was asked to check requests itself. It may read the body of the
	// request and must then put it back. When it returns a refusal, that is
	// the answer, and the workload is not asked.
	Before func(request *http.Request) *Refusal
	// RequestObserver sees the body of the request as it is relayed. The
	// body is read by the connection to the workload, which may still be
	// reading when the workload has answered: the observer must be safe to
	// write to while, and after, its attributes are asked for.
	RequestObserver pipeline.BodyObserver
	// Response is called with the head of the answer, before its body is
	// relayed, and returns what observes that body, or nil. It must not
	// change the response.
	Response func(response *http.Response) pipeline.BodyObserver
	// Done is called once for every request. For one that was relayed, it
	// is called when the relay is over, while the span of the call is still
	// open in ctx. For one the gateway refused before relaying, for lack of
	// capacity or because it is stopping, it is called with status 0 and the
	// error, after the span has ended.
	Done func(ctx context.Context, result Result)
}

// Refusal is the answer of an interface to a request it does not relay.
type Refusal struct {
	Status      int
	ContentType string
	Body        []byte
}

// Result is how a relayed request ended.
type Result struct {
	// Status is the status relayed, zero when the workload gave none.
	Status int
	// Err is what broke the relay, nil when the answer of the workload was
	// relayed whole, whatever its status.
	Err      error
	Duration time.Duration
	// RequestBytes and ResponseBytes are the sizes of the bodies relayed.
	RequestBytes  int64
	ResponseBytes int64
}

// HTTP is a running HTTP relay.
type HTTP struct {
	opts     HTTPOptions
	server   *http.Server
	proxy    *httputil.ReverseProxy
	listener net.Listener

	// closing is done when Shutdown gave up waiting: the relays that are
	// left, upgraded connections among them, are cut
	closing context.Context
	cut     context.CancelFunc
	// capturer is the pipeline, when it can capture the content of calls
	capturer pipeline.ContentCapturer
	// upgraded counts the connections that were taken over from the server
	// and are relayed as bytes, which the server no longer waits for
	upgraded atomic.Int64

	duration     metric.Float64Histogram
	wsMessages   metric.Int64Counter
	wsBytes      metric.Int64Counter
	active       metric.Int64UpDownCounter
	requestSize  metric.Int64Histogram
	responseSize metric.Int64Histogram
}

// NewHTTP returns a relay that is not listening yet.
func NewHTTP(opts HTTPOptions) (*HTTP, error) {
	if opts.Upstream == nil || opts.Upstream.BaseURL() == nil || opts.Upstream.Transport() == nil {
		return nil, fmt.Errorf("%s interface %q: the workload does not serve HTTP: set workload.http", opts.Kind, opts.Name)
	}
	if opts.Pipeline == nil {
		return nil, fmt.Errorf("%s interface %q: a pipeline is required", opts.Kind, opts.Name)
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.MeterProvider == nil {
		opts.MeterProvider = otel.GetMeterProvider()
	}
	h := &HTTP{opts: opts}
	h.capturer, _ = opts.Pipeline.(pipeline.ContentCapturer)
	h.closing, h.cut = context.WithCancel(context.Background())
	meter := opts.MeterProvider.Meter(pipeline.ScopeName)
	var err error
	if h.duration, err = meter.Float64Histogram("http.server.request.duration", metric.WithUnit("s"),
		metric.WithDescription("Duration of HTTP server requests")); err != nil {
		return nil, err
	}
	if h.active, err = meter.Int64UpDownCounter("http.server.active_requests",
		metric.WithDescription("Number of active HTTP server requests")); err != nil {
		return nil, err
	}
	if h.requestSize, err = meter.Int64Histogram("http.server.request.body.size", metric.WithUnit("By"),
		metric.WithDescription("Size of HTTP server request bodies")); err != nil {
		return nil, err
	}
	if h.responseSize, err = meter.Int64Histogram("http.server.response.body.size", metric.WithUnit("By"),
		metric.WithDescription("Size of HTTP server response bodies")); err != nil {
		return nil, err
	}
	if opts.ObserveWebSocket {
		if h.wsMessages, err = meter.Int64Counter("dh.websocket.messages", metric.WithUnit("{message}"),
			metric.WithDescription("Messages relayed on WebSocket connections, by direction")); err != nil {
			return nil, err
		}
		if h.wsBytes, err = meter.Int64Counter("dh.websocket.message.bytes", metric.WithUnit("By"),
			metric.WithDescription("Payload bytes of the messages relayed on WebSocket connections, by direction")); err != nil {
			return nil, err
		}
	}

	base := opts.Upstream.BaseURL()
	h.proxy = &httputil.ReverseProxy{
		Rewrite: func(request *httputil.ProxyRequest) {
			request.SetURL(base)
			// the query as the client wrote it, parameters that do not
			// parse included: they are the workload's to judge
			request.Out.URL.RawQuery = request.In.URL.RawQuery
			// the workload sees the host the client asked for, as it would
			// without the gateway
			request.Out.Host = request.In.Host
			// The trailers of a request are known when its body has been
			// read: the request that goes out shares them with the one that
			// came in, in place of a copy made before they were there.
			request.Out.Trailer = request.In.Trailer
			// What a proxy before the gateway said of the client stays, and
			// the gateway adds the peer it saw, as any proxy does.
			// A header that the client named in Connection was for this hop
			// only, and is not put back.
			hop := hopHeaders(request.In.Header)
			for _, name := range []string{"Forwarded", "X-Forwarded-Host", "X-Forwarded-Proto"} {
				if values, present := request.In.Header[name]; present && !hop[name] {
					request.Out.Header[name] = values
				}
			}
			var forwarded []string
			if !hop["X-Forwarded-For"] {
				forwarded = request.In.Header["X-Forwarded-For"]
			}
			if peer, _, err := net.SplitHostPort(request.In.RemoteAddr); err == nil {
				forwarded = append(append([]string(nil), forwarded...), peer)
			}
			if len(forwarded) > 0 {
				request.Out.Header.Set("X-Forwarded-For", strings.Join(forwarded, ", "))
			}
		},
		Transport: opts.Upstream.Transport(),
		// every write of the workload reaches the client at once: a token of
		// a stream is not held for the next one
		FlushInterval: -1,
		BufferPool:    buffers{},
		ModifyResponse: func(response *http.Response) error {
			current, _ := response.Request.Context().Value(relayKey{}).(*relayed)
			if current == nil {
				return nil
			}
			// The body of an upgraded connection is the connection itself:
			// there is nothing to observe. Whether the upgrade is carried out
			// is known when the connection of the client is taken over.
			if response.StatusCode == http.StatusSwitchingProtocols {
				// unless it is a WebSocket whose messages are to be counted
				if backend, is := response.Body.(io.ReadWriteCloser); is && h.opts.ObserveWebSocket &&
					strings.EqualFold(response.Header.Get("Upgrade"), "websocket") {
					session := h.webSocketSession()
					current.response.set(session)
					response.Body = &observedConn{ReadWriteCloser: backend, session: session}
				}
				return nil
			}
			// A gRPC call that ends without a message carries its status in
			// the head of the answer, which is also its end. Sent as a head
			// first and an end after, it would be a stream that ends without
			// a status: this head is not flushed ahead of the end.
			if response.Header.Get("Grpc-Status") != "" {
				current.writer.hold = true
			}
			var observer pipeline.BodyObserver
			if current.exchange.Response != nil {
				observer = current.exchange.Response(response)
			}
			if h.capturer != nil {
				observer = pipeline.Observers(observer, h.capturer.CaptureBody(pipeline.ResponseBody,
					response.Header.Get("Content-Type"), response.Header.Get("Content-Encoding")))
			}
			if observer != nil {
				current.response.set(observer)
				response.Body = &observedBody{ReadCloser: response.Body, observer: observer}
			}
			return nil
		},
		ErrorHandler: func(_ http.ResponseWriter, request *http.Request, err error) {
			// nothing is written here: the gateway answers once the pipeline
			// has recorded the failure
			if current, _ := request.Context().Value(relayKey{}).(*relayed); current != nil {
				current.err = err
			}
		},
		ErrorLog: slog.NewLogLogger(opts.Logger.Handler(), slog.LevelDebug),
	}

	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	h.server = &http.Server{Handler: http.HandlerFunc(h.serve), Protocols: protocols, ReadHeaderTimeout: 30 * time.Second}
	return h, nil
}

// webSocketSession returns what reads the frames of one upgraded
// connection, and counts its messages in the metrics as they pass: a
// session may last for hours.
func (h *HTTP) webSocketSession() *wsSession {
	count := func(direction string) func(size int64) {
		attributes := metric.WithAttributes(
			attribute.String("dh.interface", h.opts.Kind), attribute.String("dh.interface.name", h.opts.Name),
			attribute.String("direction", direction))
		return func(size int64) {
			h.wsMessages.Add(context.Background(), 1, attributes)
			h.wsBytes.Add(context.Background(), size, attributes)
		}
	}
	return &wsSession{received: newWSFrames(count("received")), sent: newWSFrames(count("sent"))}
}

// buffers lends the buffers the bodies are copied with.
type buffers struct{}

var bufferPool = sync.Pool{New: func() any { return make([]byte, 32<<10) }}

func (buffers) Get() []byte  { return bufferPool.Get().([]byte) }
func (buffers) Put(b []byte) { bufferPool.Put(b) } // nolint: staticcheck

// Start opens the port and serves in the background.
func (h *HTTP) Start() error {
	listener, err := net.Listen("tcp", h.opts.Address)
	if err != nil {
		return fmt.Errorf("%s interface %q: %w", h.opts.Kind, h.opts.Name, err)
	}
	h.listener = listener
	go func() {
		if err := h.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			h.opts.Logger.Error("interface stopped", "kind", h.opts.Kind, "name", h.opts.Name, "error", err.Error())
		}
	}()
	return nil
}

// Addr is the address the relay listens on, once started.
func (h *HTTP) Addr() string {
	if h.listener == nil {
		return ""
	}
	return h.listener.Addr().String()
}

// Shutdown stops accepting requests and waits for those in flight until ctx
// is done; then it cuts what is left. Upgraded connections, such as a
// WebSocket session, are waited for like the requests.
func (h *HTTP) Shutdown(ctx context.Context) error {
	// when the time is over, what is still relayed is cut
	stop := context.AfterFunc(ctx, h.cut)
	defer stop()
	err := h.server.Shutdown(ctx)
	if err != nil {
		h.opts.Logger.Warn("interface did not shut down in time, closing its connections",
			"kind", h.opts.Kind, "name", h.opts.Name, "error", err.Error())
		h.server.Close() // nolint: errcheck
	}
	// An upgraded connection is not the server's any more, and the server
	// does not wait for it: the relay does.
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for h.upgraded.Load() > 0 && ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-poll.C:
		}
	}
	if left := h.upgraded.Load(); left > 0 {
		h.opts.Logger.Warn("closing the upgraded connections that are still open", "kind", h.opts.Kind, "name", h.opts.Name, "connections", left)
		if err == nil {
			err = ctx.Err()
		}
	}
	h.cut()
	return err
}

// hopHeaders returns the names of the headers that a request lists in its
// Connection header, in their canonical form.
func hopHeaders(header http.Header) map[string]bool {
	var named map[string]bool
	for _, line := range header["Connection"] {
		for _, name := range strings.Split(line, ",") {
			if name = strings.TrimSpace(name); name != "" {
				if named == nil {
					named = map[string]bool{}
				}
				named[http.CanonicalHeaderKey(name)] = true
			}
		}
	}
	return named
}

// relayed is the state of one request in the reverse proxy.
type relayed struct {
	exchange Exchange
	response *lateObserver
	writer   *recorder
	err      error
	// overLimit is set when the body of the request passed maxBodySize, by
	// the connection to the workload, which reads it
	overLimit atomic.Bool
}

type relayKey struct{}

// lateObserver is the observer of a response body, which is known only when
// the head of the response has arrived.
type lateObserver struct {
	observer atomic.Pointer[pipeline.BodyObserver]
}

func (l *lateObserver) set(observer pipeline.BodyObserver) { l.observer.Store(&observer) }

func (l *lateObserver) Write([]byte) {}

func (l *lateObserver) Attributes() []attribute.KeyValue {
	if observer := l.observer.Load(); observer != nil {
		return (*observer).Attributes()
	}
	return nil
}

// observedBody shows what is read of a body to an observer.
type observedBody struct {
	io.ReadCloser
	observer pipeline.BodyObserver
	count    *atomic.Int64
	// overLimit is told when the body is larger than it may be
	overLimit *atomic.Bool
}

func (b *observedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && b.overLimit != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			b.overLimit.Store(true)
		}
	}
	if n > 0 {
		if b.count != nil {
			b.count.Add(int64(n))
		}
		if b.observer != nil {
			b.observer.Write(p[:n])
		}
	}
	return n, err
}

// recorder notes the status and the size of what is written to the client,
// and whether the connection was taken over for an upgrade. Flushing and the
// rest reach the writer through Unwrap.
type recorder struct {
	http.ResponseWriter
	status int
	bytes  int64
	// hold keeps the head of the answer until the handler returns
	hold bool
	// hijacked: the connection is relayed as bytes from here on
	hijacked bool
	// onHijack is told that the connection is about to be taken over, and
	// again, with false, when it could not be
	onHijack func(taken bool)
}

// Hijack is what the reverse proxy takes the connection over with, to carry
// an upgrade out. Until it has, the upgrade can still fail, and the client
// can still be answered.
func (r *recorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	// Said before the connection leaves what the server keeps track of: a
	// shutdown that looked between the two would find a relay with nothing
	// left to wait for, and cut the connection at once.
	if r.onHijack != nil {
		r.onHijack(true)
	}
	conn, buffered, err := http.NewResponseController(r.ResponseWriter).Hijack()
	if err != nil {
		if r.onHijack != nil {
			r.onHijack(false)
		}
		return conn, buffered, err
	}
	r.hijacked = true
	return conn, buffered, nil
}

// FlushError is what the reverse proxy flushes with.
func (r *recorder) FlushError() error {
	if r.hold {
		return nil
	}
	return http.NewResponseController(r.ResponseWriter).Flush()
}

func (r *recorder) WriteHeader(status int) {
	if r.status == 0 && (status < 100 || status > 199 || status == http.StatusSwitchingProtocols) {
		r.status = status
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *recorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(p)
	r.bytes += int64(n)
	return n, err
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (h *HTTP) serve(w http.ResponseWriter, r *http.Request) {
	begin := time.Now()
	method := attribute.String("http.request.method", r.Method)
	h.active.Add(r.Context(), 1, metric.WithAttributes(method))
	status, requestBytes, responseBytes, abort := h.relay(w, r, begin)
	h.active.Add(r.Context(), -1, metric.WithAttributes(method))

	attributes := metric.WithAttributes(method, attribute.Int("http.response.status_code", status))
	// the client may be gone: its context must not drop the measurement
	ctx := context.WithoutCancel(r.Context())
	h.duration.Record(ctx, time.Since(begin).Seconds(), attributes)
	h.requestSize.Record(ctx, requestBytes, attributes)
	h.responseSize.Record(ctx, responseBytes, attributes)
	if abort != nil {
		// The answer was cut: the connection is too, so that the client
		// does not take the part it has for the whole. A defect of the
		// gateway was logged where it happened, with its stack; the server
		// does not log this panic again.
		panic(http.ErrAbortHandler)
	}
}

// relay passes one request through the pipeline to the workload. abort, when
// not nil, is the panic with which the reverse proxy ended a response it
// could not finish.
func (h *HTTP) relay(w http.ResponseWriter, r *http.Request, begin time.Time) (status int, requestBytes, responseBytes int64, abort any) {
	var exchange Exchange
	if h.opts.Describe != nil {
		exchange = h.opts.Describe(r)
	}
	if exchange.Operation == "" {
		exchange.Operation = r.Method
	}
	// A workload may answer while it still reads the request, as a server
	// that echoes or transcodes a stream does. Over HTTP/1.1 the server of
	// this side would, by default, drop what is left of the request as soon
	// as the answer begins: the relay reads and writes at the same time.
	http.NewResponseController(w).EnableFullDuplex() // nolint: errcheck
	writer := &recorder{ResponseWriter: w}
	writer.onHijack = func(taken bool) {
		if taken {
			h.upgraded.Add(1)
		} else {
			h.upgraded.Add(-1)
		}
	}
	defer func() {
		if writer.hijacked {
			h.upgraded.Add(-1)
		}
	}()
	current := &relayed{exchange: exchange, response: &lateObserver{}, writer: writer}
	var received atomic.Int64
	tooLarge := h.opts.MaxBodySize > 0 && r.ContentLength > h.opts.MaxBodySize
	if r.Body != nil && r.Body != http.NoBody && r.ContentLength != 0 {
		if h.capturer != nil {
			exchange.RequestObserver = pipeline.Observers(exchange.RequestObserver,
				h.capturer.CaptureBody(pipeline.RequestBody, r.Header.Get("Content-Type"), r.Header.Get("Content-Encoding")))
		}
		body := r.Body
		if h.opts.MaxBodySize > 0 {
			body = http.MaxBytesReader(w, body, h.opts.MaxBodySize)
		}
		r.Body = &observedBody{ReadCloser: body, observer: exchange.RequestObserver, count: &received, overLimit: &current.overLimit}
	}

	call := pipeline.Call{
		Interface: h.opts.Kind, Name: h.opts.Name,
		Operation:       exchange.Operation,
		StatusAttribute: "http.response.status_code",
		Attributes: append([]attribute.KeyValue{
			attribute.String("http.request.method", r.Method),
			// the path and nothing after it: a query may carry a secret
			attribute.String("url.path", r.URL.Path),
		}, exchange.Attributes...),
		// the pipeline writes the context of its span here, and the request
		// carries it to the workload
		Carrier:          propagation.HeaderCarrier(r.Header),
		RequestObserver:  exchange.RequestObserver,
		ResponseObserver: current.response,
	}

	// the relay ends with the request, and when a shutdown stops waiting
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(h.closing, cancel)()

	relayed, internal := false, false
	err := h.opts.Pipeline.Stream(ctx, call, func(ctx context.Context) (int, error) {
		relayed = true
		var err error
		var refusal *Refusal
		if !tooLarge && exchange.Before != nil {
			refusal = exchange.Before(r)
		}
		switch {
		case tooLarge:
			err = fmt.Errorf("%w: the request body is %d bytes, more than the %d of maxBodySize", core.ErrTooLarge, r.ContentLength, h.opts.MaxBodySize)
		case refusal != nil:
			if refusal.ContentType != "" {
				writer.Header().Set("Content-Type", refusal.ContentType)
			}
			writer.WriteHeader(refusal.Status)
			writer.Write(refusal.Body) // nolint: errcheck
		default:
			func() {
				defer func() {
					abort = recover()
					// The reverse proxy ends an answer it cannot finish with
					// this panic. Any other is a defect of the gateway, and
					// is said to be one: it is not the workload's failure.
					if abort != nil && abort != http.ErrAbortHandler {
						internal = true
						h.opts.Logger.Error("panic while relaying a request", "kind", h.opts.Kind, "name", h.opts.Name,
							"panic", fmt.Sprint(abort), "stack", string(debug.Stack()))
					}
				}()
				h.proxy.ServeHTTP(writer, r.WithContext(context.WithValue(ctx, relayKey{}, current)))
			}()
			// the head of an upgrade is written to the connection, past the writer
			if writer.hijacked && writer.status == 0 {
				writer.status = http.StatusSwitchingProtocols
			}
			err = h.failure(ctx, r, current, abort, internal)
		}
		if exchange.Done != nil {
			exchange.Done(ctx, Result{
				Status: writer.status, Err: err, Duration: time.Since(begin),
				RequestBytes: received.Load(), ResponseBytes: writer.bytes,
			})
		}
		return writer.status, err
	})
	if !relayed && exchange.Done != nil {
		// refused before it was relayed: the interface still hears of it
		exchange.Done(ctx, Result{Err: err, Duration: time.Since(begin)})
	}
	requestBytes, responseBytes, status = received.Load(), writer.bytes, writer.status
	if err == nil || status != 0 {
		// the workload answered, or began to
		return status, requestBytes, responseBytes, abort
	}

	// the gateway answers for itself
	if errors.Is(err, context.Canceled) && r.Context().Err() != nil {
		return StatusClientClosed, requestBytes, responseBytes, abort
	}
	status = core.HTTPStatus(err)
	reason := core.Reason(err)
	if reason != "" {
		w.Header().Set(core.GatewayErrorHeader, reason)
	}
	if h.opts.WriteError != nil {
		h.opts.WriteError(w, status, reason, err.Error())
	} else {
		w.WriteHeader(status)
	}
	return status, requestBytes, responseBytes, nil
}

// ErrInternal is a defect of the gateway while it relayed a request: it is
// the error of a Result, and has no reason for the header of the gateway's
// errors, which are those a client can act on.
var ErrInternal = errors.New("gateway: internal error")

// failure names what broke a relay: the error the reverse proxy reported
// before any answer, or abort, its panic in the middle of one.
func (h *HTTP) failure(ctx context.Context, r *http.Request, current *relayed, abort any, internal bool) error {
	relayErr := current.err
	if relayErr == nil && abort == nil {
		return nil
	}
	var tooLarge *http.MaxBytesError
	switch {
	case internal:
		return fmt.Errorf("%w: %v", ErrInternal, abort)
	case errors.As(relayErr, &tooLarge), current.overLimit.Load():
		// The limit may be passed after the workload has begun to answer,
		// when it answers while it reads: the body is the client's, and the
		// workload is not to blame for the answer that is cut.
		return fmt.Errorf("%w: the request body is more than the %d bytes of maxBodySize", core.ErrTooLarge, h.opts.MaxBodySize)
	case h.closing.Err() != nil:
		// the gateway stopped waiting and cut the relay: the connection of
		// the client may be closed by now, and that is not the client leaving
		return core.ErrShutdown
	case r.Context().Err() != nil:
		// the client went away
		return context.Canceled
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return core.ErrTimeout
	case ctx.Err() != nil:
		return core.ErrShutdown
	case relayErr != nil:
		return fmt.Errorf("%w: %v", core.ErrUpstream, relayErr)
	default:
		return fmt.Errorf("%w: the answer ended before it was complete", core.ErrUpstream)
	}
}
