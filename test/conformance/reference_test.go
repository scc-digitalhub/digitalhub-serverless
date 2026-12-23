// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package conformance

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/encoding"
	_ "google.golang.org/grpc/encoding/proto"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// reference is the HTTP server the suite compares against: each route shows
// one thing a relay could get wrong.
type reference struct {
	// cancelled counts the requests of /wait whose client went away.
	cancelled atomic.Int64
}

// added are the headers the gateway adds to a request on its way, and says
// so in its documentation. Everything else must arrive as it was sent.
var added = map[string]bool{"X-Forwarded-For": true, "Traceparent": true}

func (s *reference) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	switch r.URL.Path {
	case "/echo":
		// what the server saw of the request
		body, _ := io.ReadAll(r.Body)
		sum := sha256.Sum256(body)
		var headers []string
		for name, values := range r.Header {
			if !added[name] {
				headers = append(headers, name+": "+strings.Join(values, " | "))
			}
		}
		sort.Strings(headers)
		// a client that names no host is given the address it dialled,
		// which is not the same with the gateway in between
		host := r.Host
		if strings.HasPrefix(host, "127.0.0.1:") {
			host = "the address dialled"
		}
		answer, _ := json.Marshal(map[string]any{
			"method": r.Method, "path": r.URL.EscapedPath(), "query": r.URL.RawQuery, "host": host,
			"headers": headers, "length": len(body), "sha256": hex.EncodeToString(sum[:]),
			"trailer": r.Trailer.Get("X-Request-Trailer"),
		})
		w.Header().Set("Content-Type", "application/json")
		w.Write(answer) // nolint: errcheck
	case "/added":
		// what the gateway adds to a request
		fmt.Fprintf(w, "forwarded for %q, trace %q", r.Header.Get("X-Forwarded-For"), r.Header.Get("Traceparent"))
	case "/mirror":
		// the answer begins while the request is still being read
		http.NewResponseController(w).EnableFullDuplex() // nolint: errcheck
		io.Copy(w, r.Body)                               // nolint: errcheck
	case "/status":
		code, _ := strconv.Atoi(query.Get("code"))
		if code >= 300 && code < 400 {
			w.Header().Set("Location", "/elsewhere?x=1")
		}
		if code == http.StatusNotModified {
			w.Header().Set("ETag", `"v1"`)
		}
		w.Header().Set("X-Status", query.Get("code"))
		w.WriteHeader(code)
		if code != http.StatusNoContent && code != http.StatusNotModified && r.Method != http.MethodHead {
			fmt.Fprintf(w, "status %d", code)
		}
	case "/headers":
		w.Header().Add("Set-Cookie", "a=1; Path=/")
		w.Header().Add("Set-Cookie", "b=2; HttpOnly")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Empty", "")
		w.Header().Set("Content-Type", "application/vnd.reference+json; charset=utf-8")
		w.Header().Set("Server", "reference/1.0")
		w.Write([]byte(`{}`)) // nolint: errcheck
	case "/chunked":
		// no length: the chunks say where the body ends
		for index := range 5 {
			fmt.Fprintf(w, "chunk %d\n", index)
			w.(http.Flusher).Flush()
		}
	case "/events":
		count, _ := strconv.Atoi(query.Get("n"))
		interval, _ := time.ParseDuration(query.Get("interval"))
		w.Header().Set("Content-Type", "text/event-stream")
		for index := range count {
			if index > 0 {
				time.Sleep(interval)
			}
			fmt.Fprintf(w, "data: %d\n\n", index)
			w.(http.Flusher).Flush()
		}
	case "/download":
		size, _ := strconv.Atoi(query.Get("size"))
		w.Header().Set("Content-Length", strconv.Itoa(size))
		block := make([]byte, 64<<10)
		for index := range block {
			block[index] = byte(index * 7)
		}
		for size > 0 {
			n := min(size, len(block))
			w.Write(block[:n]) // nolint: errcheck
			size -= n
		}
	case "/trailers":
		w.Header().Set("Trailer", "X-Checksum")
		w.Write([]byte("body")) // nolint: errcheck
		w.Header().Set("X-Checksum", "abc123")
	case "/gzip":
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Type", "text/plain")
		compressed := gzip.NewWriter(w)
		compressed.Write([]byte(strings.Repeat("compressed by the server ", 100))) // nolint: errcheck
		compressed.Close()
	case "/refuse":
		// answered without reading the body
		w.WriteHeader(http.StatusForbidden)
	case "/wait":
		w.Write([]byte("started\n")) // nolint: errcheck
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			s.cancelled.Add(1)
		case <-time.After(10 * time.Second):
		}
	case "/abort":
		w.Header().Set("Content-Length", "1000")
		w.Write([]byte("only the beginning")) // nolint: errcheck
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	case "/socket":
		upgrader := websocket.Upgrader{Subprotocols: []string{"reference.v1"}}
		conn, err := upgrader.Upgrade(w, r, http.Header{"X-Socket": {"yes"}})
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			kind, message, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if string(message) == "close" {
				conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(4001, "asked to")) // nolint: errcheck
				return
			}
			conn.WriteMessage(kind, message) // nolint: errcheck
		}
	default:
		http.NotFound(w, r)
	}
}

// bytesCodec carries the messages of the reference service as the bytes
// they are, so that it needs no definition; the messages of the services
// registered next to it are left to protocol buffers.
type bytesCodec struct{}

func (bytesCodec) Name() string { return "proto" }

func (bytesCodec) Marshal(v any) (mem.BufferSlice, error) {
	if message, isBytes := v.(*[]byte); isBytes {
		return mem.BufferSlice{mem.SliceBuffer(*message)}, nil
	}
	return encoding.GetCodecV2("proto").Marshal(v)
}

func (bytesCodec) Unmarshal(data mem.BufferSlice, v any) error {
	if message, isBytes := v.(*[]byte); isBytes {
		*message = data.Materialize()
		return nil
	}
	return encoding.GetCodecV2("proto").Unmarshal(data, v)
}

// grpcReference answers every method of the service reference.Echo:
//
//	Echo      each message comes back; the metadata x-in comes back as the header x-out
//	Fail      a status with a message and a detail
//	Wait      waits for the end of the call, and counts a client that left
//	Deadline  answers with the milliseconds the call has left
type grpcReference struct {
	cancelled atomic.Int64
}

func (s *grpcReference) serve(_ any, stream grpc.ServerStream) error {
	method, _ := grpc.MethodFromServerStream(stream)
	incoming, _ := metadata.FromIncomingContext(stream.Context())
	stream.SetHeader(metadata.Pairs("x-out", strings.Join(incoming.Get("x-in"), "+"), "x-out-bin", strings.Join(incoming.Get("x-in-bin"), ""))) // nolint: errcheck
	stream.SetTrailer(metadata.Pairs("x-trailer", "after"))
	switch method {
	case "/reference.Echo/Fail":
		failure, _ := status.New(codes.FailedPrecondition, "the model is not loaded").WithDetails(wrapperspb.String("a detail"))
		return failure.Err()
	case "/reference.Echo/Wait":
		<-stream.Context().Done()
		s.cancelled.Add(1)
		return status.FromContextError(stream.Context().Err()).Err()
	case "/reference.Echo/Deadline":
		left := int64(-1)
		if deadline, has := stream.Context().Deadline(); has {
			left = time.Until(deadline).Milliseconds()
		}
		answer := []byte(strconv.FormatInt(left, 10))
		return stream.SendMsg(&answer)
	case "/reference.Echo/Echo":
		for {
			var message []byte
			if err := stream.RecvMsg(&message); err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
			if err := stream.SendMsg(&message); err != nil {
				return err
			}
		}
	}
	return status.Errorf(codes.Unimplemented, "unknown method %s", method)
}
