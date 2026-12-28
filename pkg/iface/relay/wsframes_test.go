// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package relay

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
)

// wsFrame writes one frame as it is on the wire.
func wsFrame(final bool, opcode byte, payload []byte, mask []byte) []byte {
	first := opcode
	if final {
		first |= 0x80
	}
	frame := []byte{first}
	masked := byte(0)
	if mask != nil {
		masked = 0x80
	}
	switch {
	case len(payload) < 126:
		frame = append(frame, masked|byte(len(payload)))
	case len(payload) < 1<<16:
		frame = append(frame, masked|126)
		frame = binary.BigEndian.AppendUint16(frame, uint16(len(payload)))
	default:
		frame = append(frame, masked|127)
		frame = binary.BigEndian.AppendUint64(frame, uint64(len(payload)))
	}
	if mask == nil {
		return append(frame, payload...)
	}
	frame = append(frame, mask...)
	for index, value := range payload {
		frame = append(frame, value^mask[index%4])
	}
	return frame
}

func TestTheFramesOfAWebSocketAreCountedAsTheyPass(t *testing.T) {
	mask := []byte{0x11, 0x22, 0x33, 0x44}
	status := func(code uint16, reason string) []byte {
		return append(binary.BigEndian.AppendUint16(nil, code), reason...)
	}
	var stream []byte
	stream = append(stream, wsFrame(true, wsText, []byte("hello"), mask)...)                             // 1: 5 bytes
	stream = append(stream, wsFrame(true, wsBinary, bytes.Repeat([]byte{7}, 300), mask)...)              // 2: 300, a 16-bit length
	stream = append(stream, wsFrame(false, wsText, []byte("a message "), mask)...)                       // 3 begins
	stream = append(stream, wsFrame(true, wsPing, []byte("are you there"), mask)...)                     // a ping inside it
	stream = append(stream, wsFrame(false, wsContinuation, []byte("in three "), mask)...)                //
	stream = append(stream, wsFrame(true, wsContinuation, []byte("frames"), mask)...)                    // 3 ends: 25 bytes
	stream = append(stream, wsFrame(true, wsBinary, bytes.Repeat([]byte{9}, 70000), nil)...)             // 4: 70000, a 64-bit length
	stream = append(stream, wsFrame(true, wsText, nil, mask)...)                                         // 5: empty
	stream = append(stream, wsFrame(true, wsPong, nil, nil)...)                                          //
	stream = append(stream, wsFrame(true, wsClose, status(1001, "going away"), mask)...)                 // the end
	stream = append(stream, wsFrame(true, wsText, []byte("after the close, which is not sent"), nil)...) // 6, all the same

	// however the bytes are cut: by one, by pieces that split every head
	for _, piece := range []int{1, 2, 3, 5, 7, 13, 1000, 4096, len(stream)} {
		var sizes []int64
		frames := newWSFrames(func(size int64) { sizes = append(sizes, size) })
		for begin := 0; begin < len(stream); begin += piece {
			frames.Write(stream[begin:min(begin+piece, len(stream))])
		}
		messages, payload, code, closed := frames.totals()
		if messages != 6 || payload != 5+300+25+70000+0+34 || code != 1001 || !closed || fmt.Sprint(sizes) != "[5 300 25 70000 0 34]" {
			t.Errorf("In pieces of %d: %d messages, %d bytes, close %d %v, sizes %v", piece, messages, payload, code, closed, sizes)
		}
	}

	// a close without a status, and one that is not masked
	frames := newWSFrames(nil)
	frames.Write(wsFrame(true, wsClose, nil, mask))
	if _, _, code, closed := frames.totals(); code != 0 || !closed {
		t.Errorf("A close without a status: %d %v", code, closed)
	}
	frames = newWSFrames(nil)
	frames.Write(wsFrame(true, wsClose, status(1000, ""), nil))
	if _, _, code, _ := frames.totals(); code != 1000 {
		t.Errorf("A close of the server: %d", code)
	}
}

func TestBytesThatAreNotFramesAreLeftAlone(t *testing.T) {
	for name, stream := range map[string][]byte{
		"a reserved opcode":                 append(wsFrame(true, wsText, []byte("one"), nil), 0x83, 0x01, 'x'),
		"a control frame in pieces":         append(wsFrame(true, wsText, []byte("one"), nil), 0x09, 0x01, 'x'),
		"a control frame that is too long":  append(wsFrame(true, wsText, []byte("one"), nil), wsFrame(true, wsPing, bytes.Repeat([]byte{1}, 200), nil)...),
		"a continuation of nothing":         append(wsFrame(true, wsText, []byte("one"), nil), wsFrame(true, wsContinuation, []byte("x"), nil)...),
		"a length that cannot be":           append(wsFrame(true, wsText, []byte("one"), nil), 0x82, 127, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff),
		"another protocol after an upgrade": append(wsFrame(true, wsText, []byte("one"), nil), "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n and so on, for as long as it goes"...),
	} {
		frames := newWSFrames(nil)
		frames.Write(stream)
		// what follows is not read as frames, whatever it looks like
		frames.Write(wsFrame(true, wsText, []byte("two"), nil))
		frames.Write(bytes.Repeat([]byte{0x81, 0x01, 'x'}, 100))
		if messages, payload, _, _ := frames.totals(); messages != 1 || payload != 3 {
			t.Errorf("%s: %d messages, %d bytes", name, messages, payload)
		}
	}
}

func metricPoints(t *testing.T, reader *sdkmetric.ManualReader, name string) map[string]int64 {
	t.Helper()
	var collected metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &collected); err != nil {
		t.Fatal(err)
	}
	found := map[string]int64{}
	for _, scope := range collected.ScopeMetrics {
		for _, current := range scope.Metrics {
			if current.Name != name {
				continue
			}
			if sum, is := current.Data.(metricdata.Sum[int64]); is {
				for _, point := range sum.DataPoints {
					direction, _ := point.Attributes.Value("direction")
					found[direction.AsString()] += point.Value
				}
			}
		}
	}
	return found
}

func TestTheMessagesOfARelayedWebSocketAreCounted(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		t.Run(fmt.Sprintf("compressed=%v", compressed), func(t *testing.T) {
			upgrader := websocket.Upgrader{EnableCompression: compressed, Subprotocols: []string{"realtime"}}
			metrics := sdkmetric.NewManualReader()
			s := relayTo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.created"}`)) // nolint: errcheck
				for {
					kind, message, err := conn.ReadMessage()
					if err != nil {
						return
					}
					// two answers for each message
					conn.WriteMessage(kind, message)                            // nolint: errcheck
					conn.WriteMessage(websocket.BinaryMessage, []byte{1, 2, 3}) // nolint: errcheck
				}
			}), func(options *HTTPOptions, _ *pipeline.Options) {
				options.ObserveWebSocket = true
				options.MeterProvider = sdkmetric.NewMeterProvider(sdkmetric.WithReader(metrics))
			})
			dialer := websocket.Dialer{EnableCompression: compressed, Subprotocols: []string{"realtime"}}
			conn, response, err := dialer.Dial("ws"+strings.TrimPrefix(s.URL, "http")+"/v1/realtime", nil)
			if err != nil {
				t.Fatal(err)
			}
			// what the two ends agreed on is theirs: the relay took no part
			if response.Header.Get("Sec-Websocket-Protocol") != "realtime" ||
				compressed != strings.Contains(response.Header.Get("Sec-Websocket-Extensions"), "permessage-deflate") {
				t.Errorf("The upgrade: %v", response.Header)
			}
			conn.ReadMessage() // nolint: errcheck
			text := strings.Repeat("a message that compresses well. ", 40)
			sent := 0
			for range 5 {
				conn.WriteMessage(websocket.TextMessage, []byte(text)) // nolint: errcheck
				sent += len(text)
				for range 2 {
					if _, _, err := conn.ReadMessage(); err != nil {
						t.Fatal(err)
					}
				}
			}
			// while the session lasts, the metrics already have its messages
			if got := metricPoints(t, metrics, "dh.websocket.messages"); got["received"] != 5 || got["sent"] != 11 {
				t.Errorf("Messages during the session: %v", got)
			}
			conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "done"), time.Now().Add(time.Second)) // nolint: errcheck
			conn.ReadMessage()                                                                                                                         // nolint: errcheck
			conn.Close()

			span := attributesOf(t, s.spans)
			if span["dh.websocket.messages.received"] != "5" || span["dh.websocket.messages.sent"] != "11" ||
				span["dh.websocket.close_code"] != "1000" || span["dh.websocket.closed"] != "true" || span["http.response.status_code"] != "101" {
				t.Errorf("Span: %v", span)
			}
			// the bytes are those on the wire: fewer than the text, when compressed
			received := span["dh.websocket.bytes.received"]
			if (!compressed && received != fmt.Sprint(sent)) || (compressed && (received == fmt.Sprint(sent) || received == "0")) {
				t.Errorf("Bytes received %s of %d sent", received, sent)
			}
			if got := metricPoints(t, metrics, "dh.websocket.message.bytes"); fmt.Sprint(got["received"]) != received {
				t.Errorf("Bytes in the metrics: %v", got)
			}
		})
	}
}

func TestWithoutBeingAskedTheRelayDoesNotReadAnUpgradedConnection(t *testing.T) {
	upgrader := websocket.Upgrader{}
	s := relayTo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, message, _ := conn.ReadMessage()
		conn.WriteMessage(websocket.TextMessage, message) // nolint: errcheck
	}), nil)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(s.URL, "http")+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	conn.WriteMessage(websocket.TextMessage, []byte("x")) // nolint: errcheck
	conn.ReadMessage()                                    // nolint: errcheck
	conn.Close()
	if span := attributesOf(t, s.spans); span["dh.websocket.messages.received"] != "" {
		t.Errorf("Span: %v", span)
	}
}

func TestAClientThatHasSentAllItHadStillGetsTheAnswer(t *testing.T) {
	// A server that answers when the client has ended its side: the end of
	// what the client sends is passed on as that, and not as the end of
	// the connection, whether the frames are read on the way or not.
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, buffered, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		buffered.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n") // nolint: errcheck
		buffered.Flush()                                                                                              // nolint: errcheck
		received, _ := io.ReadAll(buffered)                                                                           // until the client ends its side
		conn.Write(wsFrame(true, wsText, fmt.Appendf(nil, "got %d bytes", len(received)), nil))                       // nolint: errcheck
	})
	for _, observed := range []bool{false, true} {
		s := relayTo(t, handler, func(options *HTTPOptions, _ *pipeline.Options) { options.ObserveWebSocket = observed })
		conn, err := net.Dial("tcp", strings.TrimPrefix(s.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		conn.SetDeadline(time.Now().Add(5 * time.Second)) // nolint: errcheck
		fmt.Fprintf(conn, "GET /ws HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")
		reader := bufio.NewReader(conn)
		response, err := http.ReadResponse(reader, nil)
		if err != nil || response.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("observed=%v: the upgrade: %v, %v", observed, response, err)
		}
		message := wsFrame(true, wsText, []byte("the last words"), []byte{1, 2, 3, 4})
		conn.Write(message)               // nolint: errcheck
		conn.(*net.TCPConn).CloseWrite()  // nolint: errcheck
		answer, err := io.ReadAll(reader) // what the server says after it
		want := wsFrame(true, wsText, fmt.Appendf(nil, "got %d bytes", len(message)), nil)
		if err != nil || !bytes.Equal(answer, want) {
			t.Errorf("observed=%v: after its last words the client got %q, %v", observed, answer, err)
		}
		conn.Close()
		if observed {
			if span := attributesOf(t, s.spans); span["dh.websocket.messages.received"] != "1" || span["dh.websocket.messages.sent"] != "1" {
				t.Errorf("Span: %v", span)
			}
		}
	}
}
