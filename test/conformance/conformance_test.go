// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package conformance checks that the gateway is transparent where it
// relays: the same client is run against a reference server directly and
// through the gateway, and what it observes must be the same. It is the
// transparency suite of docs/design/serverless-gateway.md, section 10, and
// runs the dhgateway executable, as a container would.
package conformance

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection"
	reflectionpb "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"

	"github.com/scc-digitalhub/digitalhub-serverless/test/harness"
)

var gatewayBinary string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "conformance-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := 1
	if gatewayBinary, err = harness.BuildBinary(harness.TargetGateway, dir, false); err != nil {
		fmt.Fprintln(os.Stderr, err)
	} else {
		code = m.Run()
	}
	os.RemoveAll(dir)
	os.Exit(code)
}

// front puts the gateway, with the given interface, in front of a workload.
func front(t *testing.T, workload harness.Passthrough) *harness.Front {
	t.Helper()
	workload.Readiness = map[string]any{"tcp": true, "period": "50ms"}
	started, err := harness.StartPassthrough(harness.Options{Target: harness.TargetGateway, Binary: gatewayBinary, WorkDir: t.TempDir()}, workload)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("Gateway output:\n%s", started.Log(40))
		}
		started.Stop()
	})
	return started
}

// client is an HTTP client that adds nothing of its own to a request and
// takes nothing from an answer.
func client() *http.Client {
	return &http.Client{
		Transport:     &http.Transport{DisableCompression: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       30 * time.Second,
	}
}

// answer describes a response as a client sees it: the status, every header
// but the date, how the body is framed, and the body.
func answer(response *http.Response, err error) string {
	if err != nil {
		return "error: " + err.Error()
	}
	defer response.Body.Close()
	body, readErr := io.ReadAll(response.Body)
	var headers []string
	for name, values := range response.Header {
		if name != "Date" {
			headers = append(headers, name+": "+strings.Join(values, " | "))
		}
	}
	sort.Strings(headers)
	var trailers []string
	for name, values := range response.Trailer {
		trailers = append(trailers, name+": "+strings.Join(values, " | "))
	}
	sort.Strings(trailers)
	shown := string(body)
	if len(body) > 512 {
		sum := sha256.Sum256(body)
		shown = fmt.Sprintf("%d bytes, sha256 %s", len(body), hex.EncodeToString(sum[:]))
	}
	return fmt.Sprintf("%d %s\nheaders: %s\nlength: %d, encoding: %v, trailers: %s\nread error: %v\n%s",
		response.StatusCode, response.Proto, strings.Join(headers, "\n         "), response.ContentLength, response.TransferEncoding,
		strings.Join(trailers, ", "), readErr != nil, shown)
}

// httpCases are the requests of the suite. Each returns what the client
// observed, as text; base is where it sends them.
var httpCases = []struct {
	name    string
	observe func(t *testing.T, base string) string
}{
	{"a request with a query, headers and a body", func(t *testing.T, base string) string {
		request, _ := http.NewRequest(http.MethodPut, base+"/echo?a=1&b=two+words&b=%zz&c", strings.NewReader("the body"))
		request.Host = "service.example:8443"
		request.Header.Set("Content-Type", "text/plain; charset=utf-8")
		request.Header.Set("Authorization", "Bearer k")
		request.Header.Set("Accept-Encoding", "br, zstd")
		request.Header.Set("User-Agent", "conformance/1.0")
		request.Header.Add("X-Multi", "one")
		request.Header.Add("X-Multi", "two")
		request.Header.Set("X-Empty", "")
		return answer(client().Do(request))
	}},
	{"a request without a body, and without a user agent", func(t *testing.T, base string) string {
		request, _ := http.NewRequest(http.MethodDelete, base+"/echo", nil)
		request.Header.Set("User-Agent", "")
		return answer(client().Do(request))
	}},
	{"a path with escapes", func(t *testing.T, base string) string {
		return answer(client().Get(base + "/echo/../echo?x=%2F%20"))
	}},
	{"a body of unknown length", func(t *testing.T, base string) string {
		request, _ := http.NewRequest(http.MethodPost, base+"/echo", io.MultiReader(strings.NewReader("in "), strings.NewReader("pieces")))
		return answer(client().Do(request))
	}},
	{"a request trailer", func(t *testing.T, base string) string {
		request, _ := http.NewRequest(http.MethodPost, base+"/echo", io.MultiReader(strings.NewReader("with a trailer")))
		request.Trailer = http.Header{"X-Request-Trailer": {"sent last"}}
		return answer(client().Do(request))
	}},
	{"a large upload", func(t *testing.T, base string) string {
		return answer(client().Post(base+"/echo", "application/octet-stream", bytes.NewReader(bytes.Repeat([]byte("0123456789abcdef"), 2<<20))))
	}},
	{"an answer that begins while the request is still sent", func(t *testing.T, base string) string {
		var observed []string
		for _, size := range []int{1 << 10, 300 << 10, 4 << 20} {
			observed = append(observed, answer(client().Post(base+"/mirror", "application/octet-stream", bytes.NewReader(bytes.Repeat([]byte("mirror me "), size/10)))))
		}
		return strings.Join(observed, "\n---\n")
	}},
	{"a large download", func(t *testing.T, base string) string {
		return answer(client().Get(base + "/download?size=33554433"))
	}},
	{"headers of an answer", func(t *testing.T, base string) string { return answer(client().Get(base + "/headers")) }},
	{"an answer in chunks", func(t *testing.T, base string) string { return answer(client().Get(base + "/chunked")) }},
	{"a trailer of an answer", func(t *testing.T, base string) string { return answer(client().Get(base + "/trailers")) }},
	{"a compressed answer", func(t *testing.T, base string) string { return answer(client().Get(base + "/gzip")) }},
	{"an answer cut short", func(t *testing.T, base string) string { return answer(client().Get(base + "/abort")) }},
	{"statuses", func(t *testing.T, base string) string {
		var observed []string
		for _, code := range []int{201, 204, 302, 304, 400, 404, 418, 500, 503} {
			observed = append(observed, answer(client().Get(fmt.Sprintf("%s/status?code=%d", base, code))))
		}
		observed = append(observed, answer(client().Head(base+"/status?code=200")), answer(client().Get(base+"/no/such/route")))
		return strings.Join(observed, "\n---\n")
	}},
	{"several requests on one connection", func(t *testing.T, base string) string {
		one := client()
		var observed []string
		for index := range 5 {
			observed = append(observed, answer(one.Get(fmt.Sprintf("%s/status?code=%d", base, 200+index))))
		}
		return strings.Join(observed, "\n---\n")
	}},
	{"HTTP/2 without TLS", func(t *testing.T, base string) string {
		protocols := new(http.Protocols)
		protocols.SetUnencryptedHTTP2(true)
		h2c := &http.Client{Transport: &http.Transport{Protocols: protocols, DisableCompression: true}}
		response, err := h2c.Post(base+"/status?code=201", "text/plain", strings.NewReader("over h2c"))
		if err != nil {
			return "error: " + err.Error()
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		// the reference speaks HTTP/1.1 only: asked directly it cannot
		// answer, and through the gateway it can
		return fmt.Sprintf("%d %s", response.StatusCode, body)
	}},
	{"a stream of events arrives as it is sent", func(t *testing.T, base string) string {
		began := time.Now()
		response, err := client().Get(base + "/events?n=5&interval=120ms")
		if err != nil {
			return "error: " + err.Error()
		}
		defer response.Body.Close()
		reader := bufio.NewReader(response.Body)
		var observed []string
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				break
			}
			if strings.HasPrefix(line, "data: ") {
				// in which interval of the stream the event arrived
				observed = append(observed, fmt.Sprintf("%s at %d", strings.TrimSpace(line), (time.Since(began)+60*time.Millisecond)/(120*time.Millisecond)))
			}
		}
		return response.Header.Get("Content-Type") + " " + strings.Join(observed, ", ")
	}},
	{"Expect: 100-continue", func(t *testing.T, base string) string {
		var observed []string
		for _, path := range []string{"/echo", "/refuse"} {
			conn, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
			if err != nil {
				return "error: " + err.Error()
			}
			conn.SetDeadline(time.Now().Add(5 * time.Second)) // nolint: errcheck
			fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: reference\r\nContent-Length: 5\r\nExpect: 100-continue\r\n\r\n", path)
			reader := bufio.NewReader(conn)
			line, _ := reader.ReadString('\n')
			if strings.Contains(line, " 100 ") {
				observed = append(observed, strings.TrimSpace(line))
				reader.ReadString('\n')     // nolint: errcheck
				conn.Write([]byte("hello")) // nolint: errcheck
				line, _ = reader.ReadString('\n')
			}
			observed = append(observed, strings.TrimSpace(line))
			conn.Close()
		}
		return strings.Join(observed, ", ")
	}},
	{"an upgrade to a WebSocket", func(t *testing.T, base string) string {
		dialer := websocket.Dialer{Subprotocols: []string{"other.v9", "reference.v1"}, HandshakeTimeout: 5 * time.Second}
		conn, response, err := dialer.Dial("ws"+strings.TrimPrefix(base, "http")+"/socket?session=7", http.Header{"X-Client": {"c"}})
		if err != nil {
			return "error: " + err.Error()
		}
		defer conn.Close()
		observed := []string{fmt.Sprint(response.StatusCode), response.Header.Get("Sec-Websocket-Protocol"), response.Header.Get("X-Socket")}
		conn.WriteMessage(websocket.TextMessage, []byte("text"))                        // nolint: errcheck
		conn.WriteMessage(websocket.BinaryMessage, bytes.Repeat([]byte{0, 255}, 70000)) // nolint: errcheck
		for range 2 {
			kind, message, err := conn.ReadMessage()
			observed = append(observed, fmt.Sprintf("%d:%d bytes:%v", kind, len(message), err))
		}
		conn.WriteMessage(websocket.TextMessage, []byte("close")) // nolint: errcheck
		_, _, err = conn.ReadMessage()
		observed = append(observed, fmt.Sprint(err))
		return strings.Join(observed, ", ")
	}},
}

// TestHTTPIsRelayedUnchanged runs every case against the reference directly
// and through each interface that relays HTTP.
func TestHTTPIsRelayedUnchanged(t *testing.T) {
	served := &reference{}
	backend := httptest.NewServer(served)
	t.Cleanup(backend.Close)
	direct := map[string]string{}
	for _, c := range httpCases {
		direct[c.name] = c.observe(t, backend.URL)
	}
	// what differs by design, and is in the documentation
	differs := map[string]func(direct, relayed string) bool{
		// the reference has no HTTP/2: the gateway speaks it for the workload
		"HTTP/2 without TLS": func(direct, relayed string) bool {
			return strings.HasPrefix(direct, "error") && relayed == "201 status 201"
		},
	}
	for _, kind := range []string{"http", "openai", "openinference"} {
		t.Run(kind, func(t *testing.T) {
			gateway := front(t, harness.Passthrough{Interface: kind, UpstreamHTTP: backend.URL})
			for _, c := range httpCases {
				relayed := c.observe(t, gateway.HTTP)
				if expected, special := differs[c.name]; special {
					if !expected(direct[c.name], relayed) {
						t.Errorf("%s:\n--- directly\n%s\n--- through the gateway\n%s", c.name, direct[c.name], relayed)
					}
					continue
				}
				if relayed != direct[c.name] {
					t.Errorf("%s:\n--- directly\n%s\n--- through the gateway\n%s", c.name, direct[c.name], relayed)
				}
				if strings.HasPrefix(direct[c.name], "error") && c.name != "an answer cut short" {
					t.Errorf("%s: the reference itself failed: %s", c.name, direct[c.name])
				}
			}

			// The gateway adds the peer it saw to X-Forwarded-For, and
			// carries the trace of the client on. With telemetry on, the
			// trace context is that of its own span; here it is off, and the
			// context arrives as the client sent it.
			request, _ := http.NewRequest(http.MethodGet, gateway.HTTP+"/added", nil)
			request.Header.Set("X-Forwarded-For", "203.0.113.7")
			request.Header.Set("Traceparent", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
			response, err := client().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(response.Body)
			response.Body.Close()
			if string(body) != `forwarded for "203.0.113.7, 127.0.0.1", trace "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"` {
				t.Errorf("What the gateway adds to a request: %s", body)
			}

			// a client that goes away is gone for the workload too
			before := served.cancelled.Load()
			ctx, cancel := context.WithCancel(context.Background())
			request, _ = http.NewRequestWithContext(ctx, http.MethodGet, gateway.HTTP+"/wait", nil)
			waiting, err := client().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			bufio.NewReader(waiting.Body).ReadString('\n') // nolint: errcheck
			cancel()
			waiting.Body.Close()
			deadline := time.Now().Add(3 * time.Second)
			for served.cancelled.Load() == before && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if served.cancelled.Load() == before {
				t.Error("The workload was not told that the client left")
			}
		})
	}
}

// call makes a call on raw bytes and describes what the client saw.
func call(conn *grpc.ClientConn, ctx context.Context, method string, request []byte, options ...grpc.CallOption) string {
	var header, trailer metadata.MD
	var reply []byte
	options = append(options, grpc.ForceCodecV2(bytesCodec{}), grpc.Header(&header), grpc.Trailer(&trailer))
	err := conn.Invoke(ctx, method, &request, &reply, options...)
	state := status.Convert(err)
	shown := string(reply)
	if len(reply) > 64 {
		sum := sha256.Sum256(reply)
		shown = fmt.Sprintf("%d bytes, sha256 %s", len(reply), hex.EncodeToString(sum[:]))
	}
	return fmt.Sprintf("%s %q details %v\nheaders x-out=%v x-out-bin=%q\ntrailers x-trailer=%v\n%s",
		state.Code(), state.Message(), state.Details(), header.Get("x-out"), header.Get("x-out-bin"), trailer.Get("x-trailer"), shown)
}

var grpcCases = []struct {
	name    string
	observe func(t *testing.T, conn *grpc.ClientConn) string
}{
	{"a call with metadata", func(t *testing.T, conn *grpc.ClientConn) string {
		ctx := metadata.AppendToOutgoingContext(context.Background(), "x-in", "one", "x-in", "two", "x-in-bin", "\x00\x01\xfe\xff", "authorization", "Bearer k")
		return call(conn, ctx, "/reference.Echo/Echo", []byte("a message"))
	}},
	{"an empty message", func(t *testing.T, conn *grpc.ClientConn) string {
		return call(conn, context.Background(), "/reference.Echo/Echo", nil)
	}},
	{"a message larger than the default limit", func(t *testing.T, conn *grpc.ClientConn) string {
		return call(conn, context.Background(), "/reference.Echo/Echo", bytes.Repeat([]byte("tensor"), 1<<20), grpc.MaxCallRecvMsgSize(64<<20))
	}},
	{"a message larger than the workload accepts", func(t *testing.T, conn *grpc.ClientConn) string {
		return call(conn, context.Background(), "/reference.Echo/Echo", make([]byte, 9<<20), grpc.MaxCallRecvMsgSize(64<<20))
	}},
	{"a compressed message", func(t *testing.T, conn *grpc.ClientConn) string {
		return call(conn, context.Background(), "/reference.Echo/Echo", bytes.Repeat([]byte("compress "), 20000), grpc.UseCompressor(gzip.Name))
	}},
	{"a status with details", func(t *testing.T, conn *grpc.ClientConn) string {
		return call(conn, context.Background(), "/reference.Echo/Fail", []byte("x"))
	}},
	{"a method the workload does not have", func(t *testing.T, conn *grpc.ClientConn) string {
		return call(conn, context.Background(), "/reference.Echo/Nothing", []byte("x"))
	}},
	{"a service the workload does not have", func(t *testing.T, conn *grpc.ClientConn) string {
		return call(conn, context.Background(), "/other.Service/Method", []byte("x"))
	}},
	{"a deadline", func(t *testing.T, conn *grpc.ClientConn) string {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		left := call(conn, ctx, "/reference.Echo/Deadline", nil)
		// the workload has the deadline of the client: about 5 s
		lines := strings.Split(left, "\n")
		var milliseconds int
		fmt.Sscan(lines[len(lines)-1], &milliseconds) // nolint: errcheck
		return fmt.Sprintf("%s, about 5 s left: %v", lines[0], milliseconds > 4000 && milliseconds <= 5000)
	}},
	{"no deadline", func(t *testing.T, conn *grpc.ClientConn) string {
		return call(conn, context.Background(), "/reference.Echo/Deadline", nil)
	}},
	{"a deadline that passes", func(t *testing.T, conn *grpc.ClientConn) string {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		began := time.Now()
		observed := call(conn, ctx, "/reference.Echo/Wait", nil)
		return fmt.Sprintf("%s, in time: %v", strings.Split(observed, " ")[0], time.Since(began) < 2*time.Second)
	}},
	{"a stream in both directions", func(t *testing.T, conn *grpc.ClientConn) string {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		stream, err := conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, "/reference.Echo/Echo", grpc.ForceCodecV2(bytesCodec{}))
		if err != nil {
			return "error: " + err.Error()
		}
		var observed []string
		// each message comes back before the next one is sent
		for index := range 10 {
			message := fmt.Appendf(nil, "message %d", index)
			if err := stream.SendMsg(&message); err != nil {
				return "error: " + err.Error()
			}
			var reply []byte
			if err := stream.RecvMsg(&reply); err != nil {
				return "error: " + err.Error()
			}
			observed = append(observed, string(reply))
		}
		stream.CloseSend() // nolint: errcheck
		var last []byte
		err = stream.RecvMsg(&last)
		return fmt.Sprintf("%s, end %v, trailer %v", strings.Join(observed, ", "), err, stream.Trailer().Get("x-trailer"))
	}},
	{"the health service", func(t *testing.T, conn *grpc.ClientConn) string {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		served, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{Service: "reference.Echo"})
		unknown, unknownErr := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{Service: "unknown"})
		return fmt.Sprintf("%v %v / %v %v", served.GetStatus(), err, unknown.GetStatus(), status.Code(unknownErr))
	}},
	{"the reflection service", func(t *testing.T, conn *grpc.ClientConn) string {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		stream, err := reflectionpb.NewServerReflectionClient(conn).ServerReflectionInfo(ctx)
		if err != nil {
			return "error: " + err.Error()
		}
		stream.Send(&reflectionpb.ServerReflectionRequest{MessageRequest: &reflectionpb.ServerReflectionRequest_ListServices{}}) // nolint: errcheck
		listed, err := stream.Recv()
		if err != nil {
			return "error: " + err.Error()
		}
		var services []string
		for _, service := range listed.GetListServicesResponse().GetService() {
			services = append(services, service.GetName())
		}
		sort.Strings(services)
		stream.CloseSend() // nolint: errcheck
		return strings.Join(services, ", ")
	}},
}

// TestGRPCIsRelayedUnchanged runs every case against the reference directly
// and through the gRPC port of the openinference interface.
func TestGRPCIsRelayedUnchanged(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := &grpcReference{}
	backend := grpc.NewServer(grpc.UnknownServiceHandler(served.serve), grpc.ForceServerCodecV2(bytesCodec{}), grpc.MaxRecvMsgSize(8<<20))
	healthServer := health.NewServer()
	healthServer.SetServingStatus("reference.Echo", healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(backend, healthServer)
	reflection.Register(backend)
	go backend.Serve(listener) // nolint: errcheck
	t.Cleanup(backend.Stop)

	dial := func(address string) *grpc.ClientConn {
		conn, err := grpc.NewClient("passthrough:///"+address, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	gateway := front(t, harness.Passthrough{Interface: "openinference", UpstreamGRPC: listener.Addr().String()})
	direct, relayed := dial(listener.Addr().String()), dial(gateway.GRPC)
	for _, c := range grpcCases {
		want, got := c.observe(t, direct), c.observe(t, relayed)
		if got != want {
			t.Errorf("%s:\n--- directly\n%s\n--- through the gateway\n%s", c.name, want, got)
		}
	}

	// a client that cancels is gone for the workload too
	before := served.cancelled.Load()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()
	call(relayed, ctx, "/reference.Echo/Wait", nil)
	deadline := time.Now().Add(3 * time.Second)
	for served.cancelled.Load() == before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if served.cancelled.Load() == before {
		t.Error("The workload was not told that the client cancelled")
	}
}
