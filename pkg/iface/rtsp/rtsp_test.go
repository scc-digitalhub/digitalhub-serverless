// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package rtsp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/jpeg"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/pion/rtp"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline/pipelinetest"
)

func configuration(t *testing.T, attributes string) *Configuration {
	t.Helper()
	created, err := NewConfiguration(func(target any) error { return json.Unmarshal([]byte(attributes), target) })
	if err != nil {
		t.Fatal(err)
	}
	return created
}

func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("Timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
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

func TestConfiguration(t *testing.T) {
	got := configuration(t, `{"kind": "rtsp", "rtsp_url": "rtsp://camera:8554/stream"}`)
	if got.Name != "rtsp" || got.ChunkBytes != 16000 || got.MaxBytes != 1440000 || got.TrimBytes != 1120000 ||
		got.ProcessingInterval != 2000 || got.MediaType != "audio" || got.VideoOutput != "jpeg" || got.Sink != nil {
		t.Errorf("Defaults: %+v", got)
	}
	got = configuration(t, `{"name": "door", "rtsp_url": "rtsps://user:pass@camera/stream", "media_type": "video", "processing_interval": 100,
		"chunk_bytes": 3200, "max_bytes": 64000, "trim_bytes": 32000, "sink": {"kind": "webhook", "url": "http://consumer"}}`)
	if got.Name != "door" || got.MediaType != "video" || got.ProcessingInterval != 100 || got.ChunkBytes != 3200 ||
		got.MaxBytes != 64000 || got.TrimBytes != 32000 || !strings.Contains(string(got.Sink), "webhook") {
		t.Errorf("Configuration: %+v", got)
	}
	for attributes, problem := range map[string]string{
		`{}`:                                   "rtsp_url is required",
		`{"rtsp_url": "http://camera/stream"}`: "must be an rtsp or rtsps URL",
		`{"rtsp_url": "camera"}`:               "must be an rtsp or rtsps URL",
		`{"rtsp_url": "rtsp://camera/s", "media_type": "subtitles"}`:                    `unsupported media type "subtitles"`,
		`{"rtsp_url": "rtsp://camera/s", "media_type": "video", "video_output": "png"}`: `unsupported video_output "png"`,
		`{"rtsp_url": "rtsp://camera/s", "processing_interval": 0}`:                     "processing_interval must be positive",
		`{"rtsp_url": "rtsp://camera/s", "trim_bytes": 0}`:                              "trim_bytes",
		`{"rtsp_url": "rtsp://camera/s", "max_bytes": 10, "trim_bytes": 20}`:            "trim_bytes",
		`{"rtsp_url": "rtsp://camera/s", "chunk_bytes": "many"}`:                        "invalid rtsp interface",
	} {
		_, err := NewConfiguration(func(target any) error { return json.Unmarshal([]byte(attributes), target) })
		if err == nil || !strings.Contains(err.Error(), problem) {
			t.Errorf("NewConfiguration(%s) = %v, want an error with %q", attributes, err, problem)
		}
	}
	// the window is of the audio only: a video interface does not care
	configuration(t, `{"rtsp_url": "rtsp://camera/s", "media_type": "video", "max_bytes": 10, "trim_bytes": 20}`)
	if got := configuration(t, `{"rtsp_url": "rtsp://camera/s", "media_type": "video", "video_output": "h264"}`); got.VideoOutput != "h264" {
		t.Errorf("VideoOutput = %q", got.VideoOutput)
	}
}

func TestLittleEndian(t *testing.T) {
	for _, test := range []struct {
		bytesPerSample int
		in, want       []byte
	}{
		{2, []byte{1, 2, 3, 4}, []byte{2, 1, 4, 3}},
		{3, []byte{1, 2, 3, 4, 5, 6}, []byte{3, 2, 1, 6, 5, 4}},
		{1, []byte{1, 2, 3}, []byte{1, 2, 3}},
		{2, nil, []byte{}},
	} {
		if got := littleEndian(test.in, test.bytesPerSample); !bytes.Equal(got, test.want) {
			t.Errorf("littleEndian(%v, %d) = %v, want %v", test.in, test.bytesPerSample, got, test.want)
		}
	}
	// the input is the decoder's: it is not written to
	in := []byte{1, 2}
	littleEndian(in, 2)
	if in[0] != 1 {
		t.Error("littleEndian changed its input")
	}
}

func TestEncodeFrameToJPEG(t *testing.T) {
	const width, height = 32, 16
	yuv := make([]byte, width*height*3/2)
	for index := range yuv {
		yuv[index] = 128
	}
	encoded, err := EncodeFrameToJPEG(yuv, width, height, 80)
	if err != nil {
		t.Fatal(err)
	}
	picture, err := jpeg.Decode(bytes.NewReader(encoded))
	if err != nil {
		t.Fatal(err)
	}
	if bounds := picture.Bounds(); bounds.Dx() != width || bounds.Dy() != height {
		t.Errorf("The JPEG is %d×%d", bounds.Dx(), bounds.Dy())
	}
	// a frame that is shorter than its size says is refused, not read past
	if _, err := EncodeFrameToJPEG(yuv[:100], width, height, 80); err == nil {
		t.Error("Expected a short frame to be refused")
	}
	if _, err := EncodeFrameToJPEG(nil, 0, 0, 80); err == nil {
		t.Error("Expected an empty frame to be refused")
	}
}

// A frame of one colour stays of that colour whatever its size. With an odd
// width or height the planes of chroma are larger than a quarter of the luma:
// taking them for a quarter leaves part of the picture without its colour.
func TestEncodeFrameToJPEGKeepsTheColourOfOddSizes(t *testing.T) {
	for _, size := range [][2]int{{32, 16}, {33, 16}, {32, 17}, {33, 17}, {1, 1}, {5, 3}} {
		width, height := size[0], size[1]
		chroma := ((width + 1) / 2) * ((height + 1) / 2)
		yuv := make([]byte, width*height+2*chroma)
		for index := range yuv {
			switch {
			case index < width*height:
				yuv[index] = 128 // luma
			case index < width*height+chroma:
				yuv[index] = 240 // Cb: strongly blue
			default:
				yuv[index] = 100 // Cr
			}
		}
		encoded, err := EncodeFrameToJPEG(yuv, width, height, 95)
		if err != nil {
			t.Errorf("%d×%d: %v", width, height, err)
			continue
		}
		picture, err := jpeg.Decode(bytes.NewReader(encoded))
		if err != nil {
			t.Fatal(err)
		}
		if bounds := picture.Bounds(); bounds.Dx() != width || bounds.Dy() != height {
			t.Errorf("%d×%d came out as %d×%d", width, height, bounds.Dx(), bounds.Dy())
		}
		for y := range height {
			for x := range width {
				red, _, blue, _ := picture.At(x, y).RGBA()
				// every pixel is the same blue; one that lost its chroma is grey or green
				if blue>>8 < 200 || red>>8 > 140 {
					t.Errorf("%d×%d: the pixel at (%d, %d) has red %d and blue %d, want the blue of the frame", width, height, x, y, red>>8, blue>>8)
				}
			}
		}
		// a frame that holds a quarter of the luma for each plane, as before,
		// is too short for an odd size and is refused, not read past
		if width%2 == 1 || height%2 == 1 {
			if _, err := EncodeFrameToJPEG(yuv[:width*height+2*(width*height/4)], width, height, 95); err == nil {
				t.Errorf("%d×%d: a frame with too little chroma was accepted", width, height)
			}
		}
	}
}

func TestContainsIDR(t *testing.T) {
	if !containsIDR([][]byte{{0x67}, {0x68}, {0x65, 1, 2}}) {
		t.Error("An access unit with a NAL unit of type 5 holds a key frame")
	}
	if containsIDR([][]byte{{0x67}, {}, {0x41, 1, 2}}) || containsIDR(nil) {
		t.Error("No NAL unit of type 5: no key frame")
	}
}

// station is an RTSP server with one stream: audio, and optionally a video
// track next to it.
type station struct {
	t       *testing.T
	port    int
	audio   *format.LPCM
	medias  []*description.Media
	mu      sync.Mutex
	server  *gortsplib.Server
	stream  *gortsplib.ServerStream
	encoder interface {
		Encode([]byte) ([]*rtp.Packet, error)
	}
	timestamp uint32
	describes int
}

func (s *station) OnDescribe(*gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.describes++
	return &base.Response{StatusCode: base.StatusOK}, s.stream, nil
}

func (s *station) OnSetup(*gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &base.Response{StatusCode: base.StatusOK}, s.stream, nil
}

func (s *station) OnPlay(*gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	return &base.Response{StatusCode: base.StatusOK}, nil
}

// newStation returns a station that is on the air. The video formats come
// before the audio, as cameras list them.
func newStation(t *testing.T, audio *format.LPCM, video ...format.Format) *station {
	t.Helper()
	s := &station{t: t, port: freePort(t), audio: audio}
	if len(video) > 0 {
		s.medias = append(s.medias, &description.Media{Type: description.MediaTypeVideo, Formats: video})
	}
	if audio != nil {
		s.medias = append(s.medias, &description.Media{Type: description.MediaTypeAudio, Formats: []format.Format{audio}})
		encoder, err := audio.CreateEncoder()
		if err != nil {
			t.Fatal(err)
		}
		s.encoder = encoder
	}
	s.start()
	t.Cleanup(s.stop)
	return s
}

func (s *station) url() string {
	return fmt.Sprintf("rtsp://127.0.0.1:%d/stream", s.port)
}

func (s *station) start() {
	s.t.Helper()
	server := &gortsplib.Server{Handler: s, RTSPAddress: fmt.Sprintf("127.0.0.1:%d", s.port)}
	if err := server.Start(); err != nil {
		s.t.Fatal(err)
	}
	stream := &gortsplib.ServerStream{Server: server, Desc: &description.Session{Title: "test", Medias: s.medias}}
	if err := stream.Initialize(); err != nil {
		s.t.Fatal(err)
	}
	s.mu.Lock()
	s.server, s.stream = server, stream
	s.mu.Unlock()
}

func (s *station) stop() {
	s.mu.Lock()
	server, stream := s.server, s.stream
	s.server, s.stream = nil, nil
	s.mu.Unlock()
	if stream != nil {
		stream.Close()
	}
	if server != nil {
		server.Close()
	}
}

// sendAudio sends samples, in the byte order of RTP, as one or more packets.
func (s *station) sendAudio(samples []byte) {
	s.t.Helper()
	packets, err := s.encoder.Encode(samples)
	if err != nil {
		s.t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, packet := range packets {
		packet.Timestamp += s.timestamp
		if err := s.stream.WritePacketRTP(s.medias[len(s.medias)-1], packet); err != nil {
			s.t.Fatal(err)
		}
	}
	s.timestamp += uint32(len(samples) / 2)
}

// sendVideo sends a packet on the video track.
func (s *station) sendVideo(payloadType uint8, payload []byte) {
	s.t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.timestamp++
	packet := &rtp.Packet{
		Header:  rtp.Header{Version: 2, PayloadType: payloadType, SequenceNumber: uint16(s.timestamp), Timestamp: s.timestamp, SSRC: 7},
		Payload: payload,
	}
	if err := s.stream.WritePacketRTP(s.medias[0], packet); err != nil {
		s.t.Fatal(err)
	}
}

func startInterface(t *testing.T, opts Options) *Server {
	t.Helper()
	if opts.ReconnectInterval == 0 {
		opts.ReconnectInterval = 20 * time.Millisecond
	}
	server, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		server.Shutdown(ctx) // nolint: errcheck
	})
	return server
}

func lastBody(recorder *pipelinetest.Recorder) []byte {
	events := recorder.Events()
	if len(events) == 0 {
		return nil
	}
	return events[len(events)-1].Body
}

func TestAudioBecomesWindowsAndAnswersReachTheSink(t *testing.T) {
	source := newStation(t, &format.LPCM{PayloadTyp: 96, BitDepth: 16, SampleRate: 16000, ChannelCount: 1})
	var mu sync.Mutex
	var posted []string
	consumer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		posted = append(posted, string(body))
		mu.Unlock()
	}))
	defer consumer.Close()
	recorder := &pipelinetest.Recorder{Answer: func(_ context.Context, ev *core.Event) (*core.Response, error) {
		return &core.Response{StatusCode: 200, Body: []byte(fmt.Sprintf("%d bytes", len(ev.Body)))}, nil
	}}
	url := strings.Replace(source.url(), "rtsp://", "rtsp://listener:secret@", 1)
	server := startInterface(t, Options{
		Configuration: configuration(t, fmt.Sprintf(`{"name": "microphone", "rtsp_url": %q, "chunk_bytes": 8, "max_bytes": 16, "trim_bytes": 8,
			"processing_interval": 10, "sink": {"kind": "webhook", "url": %q}}`, url, consumer.URL)),
		Pipeline: recorder.Pipeline(),
	})
	eventually(t, "a session", server.Connected)

	// less than a chunk: nothing for the function yet
	source.sendAudio([]byte{0x01, 0x02, 0x03, 0x04})
	time.Sleep(50 * time.Millisecond)
	if events := recorder.Events(); len(events) != 0 {
		t.Fatalf("An event of %d bytes before a chunk was complete", len(events[0].Body))
	}
	// the chunk completes: the samples arrive in the other byte order
	source.sendAudio([]byte{0x05, 0x06, 0x07, 0x08})
	eventually(t, "the first window", func() bool { return len(recorder.Events()) == 1 })
	if got := lastBody(recorder); !bytes.Equal(got, []byte{2, 1, 4, 3, 6, 5, 8, 7}) {
		t.Errorf("First window = %v", got)
	}
	// nothing new: no second event
	time.Sleep(50 * time.Millisecond)
	if got := len(recorder.Events()); got != 1 {
		t.Fatalf("%d events without new audio", got)
	}
	// the window grows to its maximum, then rolls
	source.sendAudio([]byte{0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18})
	eventually(t, "the second window", func() bool { return len(recorder.Events()) == 2 })
	if got := lastBody(recorder); !bytes.Equal(got, []byte{2, 1, 4, 3, 6, 5, 8, 7, 0x12, 0x11, 0x14, 0x13, 0x16, 0x15, 0x18, 0x17}) {
		t.Errorf("Second window = %v", got)
	}
	source.sendAudio([]byte{0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27, 0x28})
	eventually(t, "the third window", func() bool { return len(recorder.Events()) == 3 })
	if got := lastBody(recorder); !bytes.Equal(got, []byte{0x12, 0x11, 0x14, 0x13, 0x16, 0x15, 0x18, 0x17, 0x22, 0x21, 0x24, 0x23, 0x26, 0x25, 0x28, 0x27}) {
		t.Errorf("Third window = %v", got)
	}

	eventually(t, "three answers at the sink", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(posted) == 3
	})
	if got := strings.Join(posted, ","); got != "8 bytes,16 bytes,16 bytes" {
		t.Errorf("The sink received %q", got)
	}

	// what the function is given, without the password of the stream
	redacted := strings.Replace(source.url(), "rtsp://", "rtsp://listener:xxxxx@", 1)
	first := recorder.Events()[0]
	if first.Interface != "rtsp" || first.Name != "microphone" || first.Method != "rtsp" || first.Path != "" || first.URL != redacted ||
		first.ContentType != "application/octet-stream" || len(first.ID) != 32 || first.Timestamp.IsZero() {
		t.Errorf("Unexpected event: %+v", first)
	}
	want := map[string]any{"url": redacted, "media_type": "audio", "sample_rate": 16000, "channels": 1, "bit_depth": 16}
	if fmt.Sprint(first.Fields) != fmt.Sprint(want) {
		t.Errorf("Fields = %v, want %v", first.Fields, want)
	}
	call := recorder.Calls()[0]
	if call.Interface != "rtsp" || call.Name != "microphone" || call.Operation != "process microphone" {
		t.Errorf("Unexpected call: %+v", call)
	}
	for _, attribute := range call.Attributes {
		if strings.Contains(attribute.Value.Emit(), "secret") {
			t.Errorf("The password of the stream is in the telemetry: %v", attribute)
		}
	}
	if server.Addr() != redacted {
		t.Errorf("Addr() = %q", server.Addr())
	}
}

func TestOnlyTheAudioOfAStreamWithVideoIsRead(t *testing.T) {
	// a camera: H.264 video and audio in one stream
	video := &format.H264{PayloadTyp: 97, PacketizationMode: 1}
	source := newStation(t, &format.LPCM{PayloadTyp: 96, BitDepth: 16, SampleRate: 8000, ChannelCount: 2}, video)
	recorder := &pipelinetest.Recorder{}
	server := startInterface(t, Options{
		Configuration: configuration(t, fmt.Sprintf(`{"rtsp_url": %q, "chunk_bytes": 4, "max_bytes": 64, "trim_bytes": 32, "processing_interval": 10}`, source.url())),
		Pipeline:      recorder.Pipeline(),
	})
	eventually(t, "a session", server.Connected)
	for range 5 {
		source.sendVideo(97, []byte{0x65, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x99})
	}
	source.sendAudio([]byte{1, 2, 3, 4})
	for range 5 {
		source.sendVideo(97, []byte{0x41, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x99})
	}
	source.sendAudio([]byte{5, 6, 7, 8})
	eventually(t, "the window with both chunks", func() bool { return len(lastBody(recorder)) == 8 })
	if got := lastBody(recorder); !bytes.Equal(got, []byte{2, 1, 4, 3, 6, 5, 8, 7}) {
		t.Errorf("Window = %v, want the audio and nothing of the video", got)
	}
	if fields := recorder.Events()[0].Fields; fields["sample_rate"] != 8000 || fields["channels"] != 2 {
		t.Errorf("Fields = %v", fields)
	}
}

func TestAStreamWithoutTheMediaIsTriedAgain(t *testing.T) {
	// video only, and audio is what is asked for
	source := newStation(t, nil, &format.H264{PayloadTyp: 97, PacketizationMode: 1})
	log := &syncWriter{}
	server := startInterface(t, Options{
		Configuration: configuration(t, fmt.Sprintf(`{"rtsp_url": %q}`, source.url())),
		Pipeline:      (&pipelinetest.Recorder{}).Pipeline(),
		Logger:        slog.New(slog.NewTextHandler(log, nil)),
	})
	eventually(t, "two attempts", func() bool { return strings.Count(log.String(), "the stream has no audio") >= 2 })
	if server.Connected() {
		t.Error("Connected() to a stream without audio")
	}
}

func TestTheInterfaceConnectsAgain(t *testing.T) {
	source := newStation(t, &format.LPCM{PayloadTyp: 96, BitDepth: 16, SampleRate: 16000, ChannelCount: 1})
	source.stop()
	recorder := &pipelinetest.Recorder{}
	log := &syncWriter{}
	server := startInterface(t, Options{
		Configuration: configuration(t, fmt.Sprintf(`{"rtsp_url": %q, "chunk_bytes": 4, "max_bytes": 64, "trim_bytes": 32, "processing_interval": 10}`,
			strings.Replace(source.url(), "rtsp://", "rtsp://listener:secret@", 1))),
		Pipeline: recorder.Pipeline(),
		Logger:   slog.New(slog.NewTextHandler(log, nil)),
	})
	// a stream that is not there does not fail the start: it is tried again
	eventually(t, "two attempts", func() bool { return strings.Count(log.String(), "connecting again") >= 2 })
	if server.Connected() {
		t.Error("Connected() without a stream")
	}
	source.start()
	eventually(t, "a session", server.Connected)
	source.sendAudio([]byte{1, 2, 3, 4})
	eventually(t, "the first window", func() bool { return len(recorder.Events()) == 1 })

	// the stream goes away and comes back: so does the interface, with a
	// window that does not join what it heard before to what it hears now
	source.stop()
	eventually(t, "the end of the session", func() bool { return !server.Connected() })
	source.start()
	eventually(t, "a new session", server.Connected)
	source.sendAudio([]byte{5, 6, 7, 8})
	eventually(t, "a window of the new session", func() bool { return len(recorder.Events()) == 2 })
	if got := lastBody(recorder); !bytes.Equal(got, []byte{6, 5, 8, 7}) {
		t.Errorf("Window after the reconnection = %v", got)
	}
	if text := log.String(); strings.Contains(text, "secret") {
		t.Errorf("The password of the stream is in the log:\n%s", text)
	}
}

func TestShutdownLetsTheWindowInFlightReachTheSink(t *testing.T) {
	source := newStation(t, &format.LPCM{PayloadTyp: 96, BitDepth: 16, SampleRate: 16000, ChannelCount: 1})
	delivered := make(chan string, 4)
	consumer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		delivered <- string(body)
	}))
	defer consumer.Close()
	started, release := make(chan struct{}), make(chan struct{})
	recorder := &pipelinetest.Recorder{Answer: func(context.Context, *core.Event) (*core.Response, error) {
		close(started)
		<-release
		return &core.Response{StatusCode: 200, Body: []byte("heard")}, nil
	}}
	server, err := New(Options{
		Configuration: configuration(t, fmt.Sprintf(`{"rtsp_url": %q, "chunk_bytes": 4, "max_bytes": 64, "trim_bytes": 32, "processing_interval": 10,
			"sink": {"kind": "webhook", "url": %q}}`, source.url(), consumer.URL)),
		Pipeline: recorder.Pipeline(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a session", server.Connected)
	source.sendAudio([]byte{1, 2, 3, 4})
	<-started
	stopped := make(chan struct{})
	go func() {
		server.Shutdown(context.Background()) // nolint: errcheck
		close(stopped)
	}()
	select {
	case <-stopped:
		t.Fatal("Shutdown returned while a window was with the workload")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-stopped
	select {
	case body := <-delivered:
		if body != "heard" {
			t.Errorf("The sink received %q", body)
		}
	default:
		t.Error("The answer to the window in flight did not reach the sink before Shutdown returned")
	}
	if server.Connected() {
		t.Error("Connected() after the shutdown")
	}
}

func TestShutdownWhileConnecting(t *testing.T) {
	// a port that accepts and never answers
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
		}
	}()
	server, err := New(Options{
		Configuration: configuration(t, fmt.Sprintf(`{"rtsp_url": "rtsp://%s/stream"}`, listener.Addr())),
		Pipeline:      (&pipelinetest.Recorder{}).Pipeline(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	begin := time.Now()
	server.Shutdown(context.Background()) // nolint: errcheck
	if took := time.Since(begin); took > 3*time.Second {
		t.Errorf("Shutdown took %s while the interface was waiting for the stream to answer", took)
	}
}

func TestNewRefusesWhatCannotWork(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Error("Expected an interface without configuration to be refused")
	}
	if _, err := New(Options{
		Configuration: configuration(t, `{"rtsp_url": "rtsp://camera/stream", "sink": {"kind": "kafka"}}`),
		Pipeline:      (&pipelinetest.Recorder{}).Pipeline(),
	}); err == nil || !strings.Contains(err.Error(), `unknown kind "kafka"`) {
		t.Errorf("New = %v", err)
	}
}

func testLogger(log *syncWriter) *slog.Logger {
	return slog.New(slog.NewTextHandler(log, nil))
}

// syncWriter lets a test read a log that the interface writes.
type syncWriter struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buffer.Write(p)
}

func (w *syncWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buffer.String()
}
