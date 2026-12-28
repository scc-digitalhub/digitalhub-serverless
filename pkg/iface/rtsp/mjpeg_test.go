// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package rtsp

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/pion/rtp"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline/pipelinetest"
)

// picture is a JPEG of one colour, whose red tells which it is.
func picture(t *testing.T, width, height int, red uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			img.Set(x, y, color.RGBA{R: red, G: 40, B: 200, A: 255})
		}
	}
	var buffer bytes.Buffer
	if err := jpeg.Encode(&buffer, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

// redOf reads the red of the middle of a JPEG.
func redOf(t *testing.T, frame []byte) int {
	t.Helper()
	img, err := jpeg.Decode(bytes.NewReader(frame))
	if err != nil {
		t.Fatalf("Not a JPEG: %v", err)
	}
	bounds := img.Bounds()
	red, _, _, _ := img.At(bounds.Dx()/2, bounds.Dy()/2).RGBA()
	return int(red >> 8)
}

// MJPEG needs no decoder: it works in every build.
func TestMJPEGIsGivenAsTheLatestFrameInAnyBuild(t *testing.T) {
	video := &format.MJPEG{}
	source := newStation(t, nil, video)
	encoder, err := video.CreateEncoder()
	if err != nil {
		t.Fatal(err)
	}
	recorder := &pipelinetest.Recorder{}
	server := startInterface(t, Options{
		Configuration: configuration(t, fmt.Sprintf(`{"name": "gate", "rtsp_url": %q, "media_type": "video", "processing_interval": 20}`, source.url())),
		Pipeline:      recorder.Pipeline(),
	})
	eventually(t, "a session", server.Connected)

	// the frames are made first, for the sending to take its time only: each
	// is large enough to take several packets
	frames := make([][]*rtp.Packet, 21)
	for index := 1; index <= 20; index++ {
		if frames[index], err = encoder.Encode(picture(t, 640, 480, uint8(index*10))); err != nil {
			t.Fatal(err)
		}
	}
	for index := 1; index <= 20; index++ {
		source.mu.Lock()
		for _, packet := range frames[index] {
			packet.Timestamp = uint32(index * 3000)
			if err := source.stream.WritePacketRTP(source.medias[0], packet); err != nil {
				t.Fatal(err)
			}
		}
		source.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	eventually(t, "the last frame", func() bool {
		body := lastBody(recorder)
		return body != nil && redOf(t, body) >= 195
	})
	events := recorder.Events()
	if len(events) >= 20 {
		t.Errorf("%d events for 20 frames in 100 ms at one event every 20 ms", len(events))
	}
	previous := -1
	for _, ev := range events {
		red := redOf(t, ev.Body)
		if red <= previous {
			t.Errorf("A frame with red %d after one with %d", red, previous)
		}
		previous = red
		if ev.ContentType != "image/jpeg" || ev.Method != "rtsp" || ev.Name != "gate" {
			t.Errorf("Unexpected event: %+v", ev)
		}
		if ev.Fields["media_type"] != "video" || ev.Fields["width"] != 640 || ev.Fields["height"] != 480 {
			t.Errorf("Unexpected fields: %v", ev.Fields)
		}
	}
	if call := recorder.Calls()[0]; call.Operation != "process gate" {
		t.Errorf("Unexpected call: %+v", call)
	}
	count := len(recorder.Events())
	time.Sleep(100 * time.Millisecond)
	if got := len(recorder.Events()); got != count {
		t.Errorf("%d events without a new frame", got-count)
	}
}

func TestTheVideoOfAStreamIsChosenByWhatIsGiven(t *testing.T) {
	h264Media := &description.Media{Type: description.MediaTypeVideo, Formats: []format.Format{&format.H264{PayloadTyp: 96, PacketizationMode: 1}}}
	mjpegMedia := &description.Media{Type: description.MediaTypeVideo, Formats: []format.Format{&format.MJPEG{}}}
	otherMedia := &description.Media{Type: description.MediaTypeVideo, Formats: []format.Format{&format.VP8{PayloadTyp: 98}}}
	jpegOutput := configuration(t, `{"rtsp_url": "rtsp://camera/s", "media_type": "video"}`)
	h264Output := configuration(t, `{"rtsp_url": "rtsp://camera/s", "media_type": "video", "video_output": "h264"}`)

	// a camera that offers both: MJPEG needs no decoder
	reader, chosen, forma, err := newVideoSource(jpegOutput, []*description.Media{otherMedia, h264Media, mjpegMedia})
	if _, ok := reader.(*mjpegSource); !ok || chosen != mjpegMedia || forma.Codec() != "M-JPEG" || err != nil {
		t.Errorf("jpeg of H.264 and MJPEG: %T, %v", reader, err)
	}
	reader, chosen, forma, err = newVideoSource(h264Output, []*description.Media{mjpegMedia, h264Media})
	if _, ok := reader.(*bitstreamSource); !ok || chosen != h264Media || forma.Codec() != "H264" || err != nil {
		t.Errorf("h264 of H.264 and MJPEG: %T, %v", reader, err)
	}
	// H.264 as JPEG frames: as the build allows
	reader, chosen, _, err = newVideoSource(jpegOutput, []*description.Media{h264Media})
	if H264Available {
		if _, ok := reader.(*decodedSource); !ok || chosen != h264Media || err != nil {
			t.Errorf("jpeg of H.264: %T, %v", reader, err)
		}
		reader.close()
	} else if !errors.Is(err, ErrNoH264) || !strings.Contains(err.Error(), "video_output to h264") {
		t.Errorf("jpeg of H.264 without the decoder: %v", err)
	}
	if _, _, _, err := newVideoSource(h264Output, []*description.Media{mjpegMedia}); err == nil || !strings.Contains(err.Error(), "no H.264 video") {
		t.Errorf("h264 of MJPEG: %v", err)
	}
	if _, _, _, err := newVideoSource(jpegOutput, []*description.Media{otherMedia}); err == nil || !strings.Contains(err.Error(), "no MJPEG or H.264 video") {
		t.Errorf("jpeg of VP8: %v", err)
	}
}

func TestAStreamWithoutAVideoItCanGiveIsTriedAgain(t *testing.T) {
	source := newStation(t, nil, &format.VP8{PayloadTyp: 96})
	log := &syncWriter{}
	server := startInterface(t, Options{
		Configuration: configuration(t, fmt.Sprintf(`{"rtsp_url": %q, "media_type": "video"}`, source.url())),
		Pipeline:      (&pipelinetest.Recorder{}).Pipeline(),
		Logger:        testLogger(log),
	})
	eventually(t, "two attempts", func() bool { return strings.Count(log.String(), "no MJPEG or H.264 video") >= 2 })
	if server.Connected() {
		t.Error("Connected() to a stream without a video it can give")
	}
}
