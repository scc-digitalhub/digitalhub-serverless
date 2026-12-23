// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/gorilla/websocket"
)

// The mjpeg, rtsp and websocket interfaces in front of a Python function, as
// a container runs them: a camera on one side, a sink or a client on the
// other.

// testCamera serves the frames sent on its channel as an MJPEG stream.
type testCamera struct {
	server *httptest.Server
	frames chan []byte
}

func newTestCamera(t *testing.T) *testCamera {
	t.Helper()
	camera := &testCamera{frames: make(chan []byte)}
	camera.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary=frame")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		for {
			select {
			case frame := <-camera.frames:
				fmt.Fprintf(w, "--frame\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(frame))
				w.Write(frame)          // nolint: errcheck
				w.Write([]byte("\r\n")) // nolint: errcheck
				w.(http.Flusher).Flush()
			case <-r.Context().Done():
				return
			}
		}
	}))
	t.Cleanup(camera.server.Close)
	return camera
}

func (c *testCamera) send(t *testing.T, frame []byte) {
	t.Helper()
	select {
	case c.frames <- frame:
	case <-time.After(10 * time.Second):
		t.Fatal("The gateway is not reading the camera")
	}
}

// testConsumer is the destination of a webhook sink.
type testConsumer struct {
	server *httptest.Server
	mu     sync.Mutex
	bodies [][]byte
	header http.Header
}

func newTestConsumer(t *testing.T) *testConsumer {
	t.Helper()
	consumer := &testConsumer{}
	consumer.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		consumer.mu.Lock()
		consumer.bodies = append(consumer.bodies, body)
		consumer.header = r.Header.Clone()
		consumer.mu.Unlock()
	}))
	t.Cleanup(consumer.server.Close)
	return consumer
}

func (c *testConsumer) received() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([][]byte(nil), c.bodies...)
}

// wait returns what the consumer received once it has count requests.
func (c *testConsumer) wait(t *testing.T, count int) [][]byte {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if received := c.received(); len(received) >= count {
			return received
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("The sink received %d requests, want %d", len(c.received()), count)
	return nil
}

func TestMJPEGFramesReachAPythonFunctionAndItsAnswersTheSink(t *testing.T) {
	camera, consumer := newTestCamera(t), newTestConsumer(t)
	source := strings.Replace(camera.server.URL, "http://", "http://viewer:secret@", 1) + "/video.mjpg"
	g := start(t, fmt.Sprintf(`
version: 1
name: e2e-mjpeg
workload: {kind: python, handler: "e2e_media:describe", workers: 1}
interfaces:
  - kind: mjpeg
    name: gate
    url: %q
    processing_factor: 2
    sink: {kind: webhook, url: %q, method: PUT, headers: {X-Source: gate, Content-Type: application/json}, maxRetries: 0}
health: {address: "127.0.0.1:HEALTH_PORT"}
`, source, consumer.server.URL+"/results"))
	g.waitReady()

	frame := append([]byte{0xff, 0xd8, 0xff, 0xe0, 0, 16, 'J', 'F'}, bytes.Repeat([]byte{0, 0xff, '\n', '-'}, 5000)...)
	for range 4 {
		camera.send(t, frame)
		time.Sleep(50 * time.Millisecond)
	}
	// one frame in two: the second and the fourth
	received := consumer.wait(t, 2)
	time.Sleep(100 * time.Millisecond)
	if len(consumer.received()) != 2 {
		t.Fatalf("The sink received %d results for 4 frames with a factor of 2", len(consumer.received()))
	}
	if consumer.header.Get("X-Source") != "gate" || consumer.header.Get("Content-Type") != "application/json" {
		t.Errorf("Headers of the webhook: %v", consumer.header)
	}
	redacted := strings.Replace(camera.server.URL, "http://", "http://viewer:xxxxx@", 1) + "/video.mjpg"
	for index, body := range received {
		var seen struct {
			BodyType    string            `json:"body_type"`
			Size        int               `json:"size"`
			Start       []int             `json:"start"`
			ContentType string            `json:"content_type"`
			Method      string            `json:"method"`
			Path        string            `json:"path"`
			URL         string            `json:"url"`
			Fields      map[string]any    `json:"fields"`
			FieldTypes  map[string]string `json:"field_types"`
			Trigger     []string          `json:"trigger"`
		}
		if err := json.Unmarshal(body, &seen); err != nil {
			t.Fatalf("The sink received %q", body)
		}
		// a frame is bytes, whatever is in it
		if seen.BodyType != "bytes" || seen.Size != len(frame) || fmt.Sprint(seen.Start) != "[255 216 255 224 0 16 74 70]" || seen.ContentType != "image/jpeg" {
			t.Errorf("The function was given a body of type %s, %d bytes, starting %v, content type %q", seen.BodyType, seen.Size, seen.Start, seen.ContentType)
		}
		if seen.Method != "" || seen.URL != redacted || seen.Path != redacted || fmt.Sprint(seen.Trigger) != "[mjpeg gate]" {
			t.Errorf("Unexpected event: %+v", seen)
		}
		if seen.Fields["frame_num"] != float64(2*(index+1)) || seen.FieldTypes["frame_num"] != "int" ||
			seen.Fields["url"] != redacted || seen.FieldTypes["timestamp"] != "str" {
			t.Errorf("Unexpected fields: %v %v", seen.Fields, seen.FieldTypes)
		}
	}
	if output := g.log.String(); strings.Contains(output, "secret") {
		t.Error("The password of the camera is in the output of the gateway")
	}
	if !strings.Contains(g.log.String(), `"msg":"interface reading"`) {
		t.Error("Expected the gateway to log what the interface reads")
	}

	// a stop ends the reading and the gateway leaves cleanly
	g.cmd.Process.Signal(syscall.SIGTERM) // nolint: errcheck
	if code := g.exit(15 * time.Second); code != 0 {
		t.Errorf("Exit code %d after SIGTERM", code)
	}
}

func TestMJPEGFramesAreServedAgainByAnMJPEGSink(t *testing.T) {
	camera := newTestCamera(t)
	sinkPort := freePort(t)
	g := start(t, fmt.Sprintf(`
version: 1
workload: {kind: python, handler: "e2e_media:same", workers: 2}
interfaces:
  - kind: mjpeg
    url: %q
    sink: {kind: mjpeg, port: %d, path: /processed, boundary: out}
health: {address: "127.0.0.1:HEALTH_PORT"}
`, camera.server.URL, sinkPort))
	g.waitReady()

	// a frame that does not come out fails the test, it does not hang it
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/processed", sinkPort), nil)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if got := response.Header.Get("Content-Type"); got != "multipart/x-mixed-replace; boundary=out" {
		t.Errorf("Content-Type of the sink = %q", got)
	}
	reader := bufio.NewReader(response.Body)
	// with two workers the frames still come out in the order of the camera
	for index := range 20 {
		frame := []byte(fmt.Sprintf("\xff\xd8 frame %02d %s", index, strings.Repeat("x", 3000)))
		camera.send(t, frame)
		boundary, _ := reader.ReadString('\n')
		contentType, _ := reader.ReadString('\n')
		length, _ := reader.ReadString('\n')
		reader.ReadString('\n') // nolint: errcheck
		body := make([]byte, len(frame))
		if _, err := io.ReadFull(reader, body); err != nil {
			t.Fatal(err)
		}
		reader.Discard(2) // nolint: errcheck
		if strings.TrimSpace(boundary) != "--out" || !strings.Contains(contentType, "image/jpeg") ||
			!strings.Contains(length, fmt.Sprint(len(frame))) || !bytes.Equal(body, frame) {
			t.Fatalf("Frame %d came out as %q %q %q %q", index, boundary, contentType, length, body[:16])
		}
	}
}

func TestASlowFunctionIsGivenTheLatestFrame(t *testing.T) {
	camera, consumer := newTestCamera(t), newTestConsumer(t)
	g := start(t, fmt.Sprintf(`
version: 1
workload: {kind: python, handler: "e2e_media:slow", workers: 1}
interfaces:
  - kind: mjpeg
    url: %q
    sink: {kind: webhook, url: %q, maxRetries: 0}
health: {address: "127.0.0.1:HEALTH_PORT"}
metrics: {prometheus: true}
`, camera.server.URL, consumer.server.URL))
	g.waitReady()

	// 40 frames in about 0.8 s to a function that takes 0.2 s for each
	begin := time.Now()
	for index := range 40 {
		camera.send(t, []byte(fmt.Sprintf("frame %02d", index)))
		time.Sleep(20 * time.Millisecond)
	}
	if took := time.Since(begin); took > 5*time.Second {
		t.Errorf("The camera took %s to send 40 frames: the gateway made it wait", took)
	}
	// the last frame is processed, whatever was dropped before it
	deadline := time.Now().Add(10 * time.Second)
	for {
		received := consumer.received()
		if len(received) > 0 && string(received[len(received)-1]) == "frame 39" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("The last frame did not reach the sink; it received %d results", len(received))
		}
		time.Sleep(20 * time.Millisecond)
	}
	received := consumer.received()
	if len(received) < 2 || len(received) > 12 {
		t.Errorf("%d of 40 frames were processed by a function that takes 0.2 s in about a second", len(received))
	}
	previous := ""
	for _, body := range received {
		if string(body) <= previous {
			t.Errorf("Frame %q reached the sink after %q", body, previous)
		}
		previous = string(body)
	}

	// the frames that gave way are counted
	response, err := http.Get(g.Health + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	metrics, _ := io.ReadAll(response.Body)
	dropped := 0
	for _, line := range strings.Split(string(metrics), "\n") {
		if strings.HasPrefix(line, "dh_events_dropped_total{") && strings.Contains(line, `dh_interface="mjpeg"`) {
			fmt.Sscan(line[strings.LastIndex(line, " ")+1:], &dropped) // nolint: errcheck
		}
	}
	if dropped != 40-len(received) {
		t.Errorf("dh_events_dropped_total = %d, want the %d frames that were not processed", dropped, 40-len(received))
	}
}

func TestOnlyGoodAnswersReachTheSink(t *testing.T) {
	camera, consumer := newTestCamera(t), newTestConsumer(t)
	g := start(t, fmt.Sprintf(`
version: 1
workload: {kind: python, handler: "e2e_media:picky", workers: 1}
interfaces:
  - kind: mjpeg
    url: %q
    sink: {kind: webhook, url: %q, maxRetries: 0}
health: {address: "127.0.0.1:HEALTH_PORT"}
`, camera.server.URL, consumer.server.URL))
	g.waitReady()
	for _, frame := range []string{"one", "raise", "refuse", "silent", "two"} {
		camera.send(t, []byte(frame))
		time.Sleep(100 * time.Millisecond)
	}
	received := consumer.wait(t, 2)
	time.Sleep(100 * time.Millisecond)
	var bodies []string
	for _, body := range consumer.received() {
		bodies = append(bodies, string(body))
	}
	if len(received) != 2 || strings.Join(bodies, ",") != "saw one,saw two" {
		t.Errorf("The sink received %q, want the two answers that are neither an error nor empty", bodies)
	}
	// the gateway goes on after a function that raised
	if code, _ := g.status("/ready"); code != http.StatusOK {
		t.Errorf("/ready = %d", code)
	}
}

func dialWebSocket(t *testing.T, port int) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(fmt.Sprintf("ws://127.0.0.1:%d/ws", port), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func readMessage(t *testing.T, conn *websocket.Conn) (int, string) {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(10 * time.Second)) // nolint: errcheck
	messageType, message, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("Waiting for an answer: %v", err)
	}
	return messageType, string(message)
}

func TestWebSocketMessagesReachAPythonFunctionAndItsAnswersTheirClients(t *testing.T) {
	port := freePort(t)
	g := start(t, fmt.Sprintf(`
version: 1
workload: {kind: python, handler: "e2e_media:acknowledge", workers: 2}
interfaces:
  - {kind: websocket, name: chat, websocket_addr: "127.0.0.1:%d", processing_interval: 20}
health: {address: "127.0.0.1:HEALTH_PORT"}
`, port))
	g.waitReady()
	first, second := dialWebSocket(t, port), dialWebSocket(t, port)

	// two workers: two clients, and a third is told there is no place
	_, response, err := websocket.DefaultDialer.Dial(fmt.Sprintf("ws://127.0.0.1:%d/ws", port), nil)
	if err == nil || response == nil || response.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("A third client: %v %v, want 503", response, err)
	}

	first.WriteMessage(websocket.TextMessage, []byte("hello from the first")) // nolint: errcheck
	if messageType, answer := readMessage(t, first); messageType != websocket.TextMessage || answer != "ACK: hello from the first" {
		t.Errorf("The first client received %d %q", messageType, answer)
	}
	second.WriteMessage(websocket.TextMessage, []byte("hello from the second")) // nolint: errcheck
	if _, answer := readMessage(t, second); answer != "ACK: hello from the second" {
		t.Errorf("The second client received %q", answer)
	}

	// what the function sees of a message
	var who [2]struct {
		Connection string `json:"connection"`
		Method     string `json:"method"`
		Trigger    string `json:"trigger"`
	}
	for index, conn := range []*websocket.Conn{first, second} {
		conn.WriteMessage(websocket.TextMessage, []byte("who")) // nolint: errcheck
		_, answer := readMessage(t, conn)
		if err := json.Unmarshal([]byte(answer), &who[index]); err != nil {
			t.Fatalf("Answer = %q", answer)
		}
	}
	if who[0].Method != "websocket" || who[0].Trigger != "websocket" || who[0].Connection == "" || who[0].Connection == who[1].Connection {
		t.Errorf("The function saw %+v", who)
	}

	// bytes that are not text come back as a binary message
	first.WriteMessage(websocket.BinaryMessage, []byte{0xff, 0xfe, 0x01}) // nolint: errcheck
	if messageType, answer := readMessage(t, first); messageType != websocket.BinaryMessage || answer != "\x01\xfe\xff" {
		t.Errorf("Answer to a binary message = %d %q", messageType, answer)
	}
	// a function that raises says nothing to the client, and the next
	// message is answered
	first.WriteMessage(websocket.TextMessage, []byte("fail")) // nolint: errcheck
	time.Sleep(200 * time.Millisecond)
	first.WriteMessage(websocket.TextMessage, []byte("again")) // nolint: errcheck
	if _, answer := readMessage(t, first); answer != "ACK: again" {
		t.Errorf("Answer after a failure = %q", answer)
	}

	// a stop tells the clients, and the gateway leaves cleanly
	g.cmd.Process.Signal(syscall.SIGTERM)                   // nolint: errcheck
	first.SetReadDeadline(time.Now().Add(10 * time.Second)) // nolint: errcheck
	if _, _, err := first.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseGoingAway) {
		t.Errorf("At the stop the client read %v, want a close with 'going away'", err)
	}
	if code := g.exit(15 * time.Second); code != 0 {
		t.Errorf("Exit code %d after SIGTERM", code)
	}
}

func TestWebSocketStreamReachesAPythonFunctionAsWindows(t *testing.T) {
	port := freePort(t)
	g := start(t, fmt.Sprintf(`
version: 1
workload: {kind: python, handler: "e2e_media:acknowledge", workers: 1}
interfaces:
  - {kind: websocket, websocket_addr: "127.0.0.1:%d", is_stream: true, chunk_bytes: 4, max_bytes: 8, trim_bytes: 4, processing_interval: 20}
health: {address: "127.0.0.1:HEALTH_PORT"}
`, port))
	g.waitReady()
	conn := dialWebSocket(t, port)
	for _, step := range [][2]string{{"ab", ""}, {"cd", "ACK: abcd"}, {"efgh", "ACK: abcdefgh"}, {"ijkl", "ACK: efghijkl"}} {
		conn.WriteMessage(websocket.BinaryMessage, []byte(step[0])) // nolint: errcheck
		if step[1] == "" {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		if _, answer := readMessage(t, conn); answer != step[1] {
			t.Errorf("After %q the answer is %q, want %q", step[0], answer, step[1])
		}
	}
}

// audioStation is an RTSP server with one stream of 16-bit mono PCM.
type audioStation struct {
	stream *gortsplib.ServerStream
}

func (s *audioStation) OnDescribe(*gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return &base.Response{StatusCode: base.StatusOK}, s.stream, nil
}

func (s *audioStation) OnSetup(*gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return &base.Response{StatusCode: base.StatusOK}, s.stream, nil
}

func (s *audioStation) OnPlay(*gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	return &base.Response{StatusCode: base.StatusOK}, nil
}

func TestRTSPAudioReachesAPythonFunctionAsWindows(t *testing.T) {
	port := freePort(t)
	audio := &format.LPCM{PayloadTyp: 96, BitDepth: 16, SampleRate: 16000, ChannelCount: 1}
	session := &description.Session{Title: "e2e", Medias: []*description.Media{{Type: description.MediaTypeAudio, Formats: []format.Format{audio}}}}
	station := &audioStation{}
	server := &gortsplib.Server{Handler: station, RTSPAddress: fmt.Sprintf("127.0.0.1:%d", port)}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	station.stream = &gortsplib.ServerStream{Server: server, Desc: session}
	if err := station.stream.Initialize(); err != nil {
		t.Fatal(err)
	}
	defer station.stream.Close()
	encoder, err := audio.CreateEncoder()
	if err != nil {
		t.Fatal(err)
	}

	consumer := newTestConsumer(t)
	g := start(t, fmt.Sprintf(`
version: 1
workload: {kind: python, handler: "e2e_media:describe", workers: 1}
interfaces:
  - kind: rtsp
    name: microphone
    rtsp_url: "rtsp://127.0.0.1:%d/stream"
    media_type: audio
    chunk_bytes: 320
    max_bytes: 640
    trim_bytes: 320
    processing_interval: 50
    sink: {kind: webhook, url: %q, maxRetries: 0}
health: {address: "127.0.0.1:HEALTH_PORT"}
`, port, consumer.server.URL))
	g.waitReady()

	// 10 ms of audio at a time, every sample 0x0102 in the byte order of RTP
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		samples := bytes.Repeat([]byte{0x01, 0x02}, 160)
		var timestamp uint32
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
			}
			packets, err := encoder.Encode(samples)
			if err != nil {
				return
			}
			for _, packet := range packets {
				packet.Timestamp += timestamp
				station.stream.WritePacketRTP(session.Medias[0], packet) // nolint: errcheck
			}
			timestamp += 160
		}
	}()

	received := consumer.wait(t, 3)
	var seen struct {
		BodyType    string         `json:"body_type"`
		Size        int            `json:"size"`
		Start       []int          `json:"start"`
		ContentType string         `json:"content_type"`
		Method      string         `json:"method"`
		URL         string         `json:"url"`
		Fields      map[string]any `json:"fields"`
		Trigger     []string       `json:"trigger"`
	}
	if err := json.Unmarshal(received[2], &seen); err != nil {
		t.Fatalf("The sink received %q", received[2])
	}
	// the window is full by the third event, and its samples are little-endian
	if seen.BodyType != "bytes" || seen.Size != 640 || fmt.Sprint(seen.Start) != "[2 1 2 1 2 1 2 1]" || seen.ContentType != "application/octet-stream" {
		t.Errorf("The function was given a body of type %s, %d bytes, starting %v, content type %q", seen.BodyType, seen.Size, seen.Start, seen.ContentType)
	}
	if seen.Method != "rtsp" || fmt.Sprint(seen.Trigger) != "[rtsp microphone]" || !strings.HasPrefix(seen.URL, "rtsp://127.0.0.1:") {
		t.Errorf("Unexpected event: %+v", seen)
	}
	if seen.Fields["media_type"] != "audio" || seen.Fields["sample_rate"] != float64(16000) || seen.Fields["channels"] != float64(1) || seen.Fields["bit_depth"] != float64(16) {
		t.Errorf("Unexpected fields: %v", seen.Fields)
	}

	g.cmd.Process.Signal(syscall.SIGTERM) // nolint: errcheck
	if code := g.exit(15 * time.Second); code != 0 {
		t.Errorf("Exit code %d after SIGTERM", code)
	}
}

// The H.264 of a camera reaches the function as it came, from its key frame,
// in a gateway built without a decoder as in one built with it.
func TestRTSPH264ReachesAPythonFunctionUndecoded(t *testing.T) {
	// the first frames of the video of the benchmarks, without their
	// delimiters: the first is a key frame with its parameter sets
	data, err := os.ReadFile(filepath.Join("..", "..", "test", "bench", "media", "synthetic-720p30.h264"))
	if err != nil {
		t.Skipf("the synthetic video is not there: %v", err)
	}
	var frames [][][]byte
	for _, unit := range bytes.Split(data, []byte{0, 0, 1}) {
		// a NAL unit does not end with a zero: one there is the first byte
		// of the next start code
		if unit = bytes.TrimRight(unit, "\x00"); len(unit) == 0 {
			continue
		}
		switch h264.NALUType(unit[0] & 0x1f) {
		case h264.NALUTypeAccessUnitDelimiter:
			frames = append(frames, nil)
		case h264.NALUTypeSEI:
		default:
			frames[len(frames)-1] = append(frames[len(frames)-1], unit)
		}
	}

	port := freePort(t)
	video := &format.H264{PayloadTyp: 96, PacketizationMode: 1}
	session := &description.Session{Title: "e2e", Medias: []*description.Media{{Type: description.MediaTypeVideo, Formats: []format.Format{video}}}}
	station := &audioStation{}
	server := &gortsplib.Server{Handler: station, RTSPAddress: fmt.Sprintf("127.0.0.1:%d", port)}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	station.stream = &gortsplib.ServerStream{Server: server, Desc: session}
	if err := station.stream.Initialize(); err != nil {
		t.Fatal(err)
	}
	defer station.stream.Close()
	encoder, err := video.CreateEncoder()
	if err != nil {
		t.Fatal(err)
	}

	consumer := newTestConsumer(t)
	g := start(t, fmt.Sprintf(`
version: 1
workload: {kind: python, handler: "e2e_media:describe", workers: 1}
interfaces:
  - kind: rtsp
    name: door
    rtsp_url: "rtsp://127.0.0.1:%d/stream"
    media_type: video
    video_output: h264
    processing_interval: 50
    sink: {kind: webhook, url: %q, maxRetries: 0}
health: {address: "127.0.0.1:HEALTH_PORT"}
`, port, consumer.server.URL))
	g.waitReady()

	// the first ten frames, again and again: a key frame every ten
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for index := 0; ; index++ {
			select {
			case <-stop:
				return
			case <-ticker.C:
			}
			packets, err := encoder.Encode(frames[index%10])
			if err != nil {
				return
			}
			for _, packet := range packets {
				packet.Timestamp = uint32(index * 3000)
				station.stream.WritePacketRTP(session.Medias[0], packet) // nolint: errcheck
			}
		}
	}()

	received := consumer.wait(t, 3)
	var seen struct {
		BodyType    string            `json:"body_type"`
		Size        int               `json:"size"`
		Start       []int             `json:"start"`
		ContentType string            `json:"content_type"`
		Method      string            `json:"method"`
		Fields      map[string]any    `json:"fields"`
		FieldTypes  map[string]string `json:"field_types"`
		Trigger     []string          `json:"trigger"`
	}
	if err := json.Unmarshal(received[2], &seen); err != nil {
		t.Fatalf("The sink received %q", received[2])
	}
	// Annex B, from the SPS before the key frame
	if seen.BodyType != "bytes" || seen.ContentType != "video/h264" || fmt.Sprint(seen.Start[:5]) != "[0 0 0 1 103]" || seen.Size < 1000 {
		t.Errorf("The function was given a body of type %s, %d bytes, starting %v, content type %q", seen.BodyType, seen.Size, seen.Start, seen.ContentType)
	}
	if seen.Method != "rtsp" || fmt.Sprint(seen.Trigger) != "[rtsp door]" {
		t.Errorf("Unexpected event: %+v", seen)
	}
	frameCount, _ := seen.Fields["frames"].(float64)
	if seen.Fields["media_type"] != "video" || seen.Fields["width"] != float64(1280) || seen.Fields["height"] != float64(720) ||
		frameCount < 1 || frameCount > 10 || seen.FieldTypes["frames"] != "int" {
		t.Errorf("Unexpected fields: %v (%v)", seen.Fields, seen.FieldTypes)
	}
	// the number of the group, by which a function keeps its decoder between events
	if group, _ := seen.Fields["group"].(float64); group < 1 || seen.FieldTypes["group"] != "int" {
		t.Errorf("The group of the event is %v (%s)", seen.Fields["group"], seen.FieldTypes["group"])
	}

	g.cmd.Process.Signal(syscall.SIGTERM) // nolint: errcheck
	if code := g.exit(15 * time.Second); code != 0 {
		t.Errorf("Exit code %d after SIGTERM", code)
	}
}

func TestMediaConfigurationsAreCheckedBeforeAnythingStarts(t *testing.T) {
	for name, test := range map[string]struct{ iface, problem string }{
		"a sink in the previous format": {
			`{kind: mjpeg, url: "http://camera/stream", sink: {kind: mjpeg, attributes: {port: 8081}}}`, "attributes"},
		"a sink of an unknown kind": {
			`{kind: rtsp, rtsp_url: "rtsp://camera/stream", sink: {kind: kafka}}`, "/interfaces/0/sink"},
		"a stream that is not RTSP": {
			`{kind: rtsp, rtsp_url: "http://camera/stream"}`, "must be an rtsp or rtsps URL"},
		"a camera that is not HTTP": {
			`{kind: mjpeg, url: "rtsp://camera/stream"}`, "must be an http or https URL"},
		"a window that cannot roll": {
			`{kind: websocket, websocket_addr: ":9001", is_stream: true, max_bytes: 100, trim_bytes: 200}`, "trim_bytes"},
		"an interval of no time": {
			`{kind: rtsp, rtsp_url: "rtsp://camera/stream", processing_interval: 0}`, "processing_interval"},
		"a video output that does not exist": {
			`{kind: rtsp, rtsp_url: "rtsp://camera/stream", media_type: video, video_output: png}`, "video_output"},
		"a websocket sink without a destination": {
			`{kind: mjpeg, url: "http://camera/stream", sink: {kind: websocket}}`, "url"},
	} {
		t.Run(name, func(t *testing.T) {
			config := "version: 1\nworkload: {kind: python, handler: 'e2e_media:same'}\ninterfaces:\n  - " + test.iface + "\n"
			path := filepath.Join(t.TempDir(), "dh-gateway.yaml")
			if err := os.WriteFile(path, []byte(config), 0o644); err != nil {
				t.Fatal(err)
			}
			code, output := runCommand(t, "validate", "--config", path)
			if code != 125 || !strings.Contains(output, test.problem) {
				t.Errorf("validate = %d %q, want 125 and %q", code, output, test.problem)
			}
		})
	}

	// video is valid in any build: whether the H.264 of a camera can be
	// given as JPEG frames is known only once it is read
	for _, output := range []string{"jpeg", "h264"} {
		path := filepath.Join(t.TempDir(), "dh-gateway.yaml")
		config := "version: 1\nworkload: {kind: python, handler: 'e2e_media:same'}\ninterfaces:\n  - {kind: rtsp, rtsp_url: 'rtsp://camera/stream', media_type: video, video_output: " + output + "}\n"
		if err := os.WriteFile(path, []byte(config), 0o644); err != nil {
			t.Fatal(err)
		}
		if code, output := runCommand(t, "validate", "--config", path); code != 0 {
			t.Errorf("validate = %d %q", code, output)
		}
	}

	// the examples of the schema that this version runs
	valid, _ := filepath.Abs(filepath.Join("..", "..", "pkg", "config", "testdata", "valid"))
	for _, file := range []string{"mjpeg-sink.yaml", "mjpeg-websocket-sink.yaml", "rtsp-webhook.yaml", "websocket-python.yaml"} {
		if code, output := runCommand(t, "validate", "--config", filepath.Join(valid, file)); code != 0 {
			t.Errorf("validate %s = %d %q", file, code, output)
		}
	}
}
