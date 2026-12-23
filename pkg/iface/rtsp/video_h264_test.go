// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

//go:build openh264

package rtsp

import (
	"bytes"
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/format"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline/pipelinetest"
)

// The video of the benchmarks: 150 frames of 1280×720, each with its index
// as a bar code in the top-left corner (test/bench/README.md).
const syntheticVideo = "../../../test/bench/media/synthetic-720p30.h264"

// accessUnits cuts an Annex B stream, in which a delimiter starts every
// frame, into the NAL units of each frame.
func accessUnits(t *testing.T, path string) (frames [][][]byte, sps, pps []byte) {
	t.Helper()
	data, err := os.ReadFile(filepath.FromSlash(path))
	if err != nil {
		t.Skipf("the synthetic video is not there: %v", err)
	}
	var current [][]byte
	startCode := []byte{0, 0, 1}
	position := bytes.Index(data, startCode)
	for position >= 0 {
		begin := position + len(startCode)
		next := bytes.Index(data[begin:], startCode)
		end := len(data)
		if next >= 0 {
			end = begin + next
			if end > begin && data[end-1] == 0 {
				end--
			}
		}
		if unit := data[begin:end]; len(unit) > 0 {
			switch unit[0] & 0x1f {
			case 9: // access unit delimiter
				if len(current) > 0 {
					frames = append(frames, current)
				}
				current = nil
			case 6: // SEI
			case 7:
				sps = unit
				current = append(current, unit)
			case 8:
				pps = unit
				current = append(current, unit)
			default:
				current = append(current, unit)
			}
		}
		if next < 0 {
			break
		}
		position = begin + next
	}
	if len(current) > 0 {
		frames = append(frames, current)
	}
	return frames, sps, pps
}

// barCode reads the index a frame of the synthetic video carries; valid is
// false when the two rows of the code do not agree.
func barCode(picture image.Image) (index int, valid bool) {
	const bits, square, left, top = 16, 40, 8, 8
	var rows [2]int
	for row := range rows {
		for bit := range bits {
			luma, _, _, _ := picture.At(left+bit*square+square/2, top+row*square+square/2).RGBA()
			rows[row] <<= 1
			if luma > 0x7fff {
				rows[row] |= 1
			}
		}
	}
	return rows[0], rows[0]^rows[1] == 1<<bits-1
}

func TestVideoBecomesTheLatestFrameAsAJPEG(t *testing.T) {
	if !H264Available {
		t.Fatal("H264Available is false in a build with the openh264 tag")
	}
	frames, sps, pps := accessUnits(t, syntheticVideo)
	if len(frames) != 150 || sps == nil || pps == nil {
		t.Fatalf("The synthetic video has %d frames", len(frames))
	}
	video := &format.H264{PayloadTyp: 96, SPS: sps, PPS: pps, PacketizationMode: 1}
	source := newStation(t, nil, video)
	encoder, err := video.CreateEncoder()
	if err != nil {
		t.Fatal(err)
	}
	recorder := &pipelinetest.Recorder{}
	server := startInterface(t, Options{
		Configuration: configuration(t, fmt.Sprintf(`{"name": "door", "rtsp_url": %q, "media_type": "video", "processing_interval": 20}`, source.url())),
		Pipeline:      recorder.Pipeline(),
	})
	eventually(t, "a session", server.Connected)

	send := func(index int) {
		packets, err := encoder.Encode(frames[index])
		if err != nil {
			t.Fatal(err)
		}
		source.mu.Lock()
		defer source.mu.Unlock()
		for _, packet := range packets {
			packet.Timestamp = uint32(index * 3000)
			if err := source.stream.WritePacketRTP(source.medias[0], packet); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The stream is joined in the middle: frames 10 to 29 cannot be decoded
	// without the key frame before them, which is frame 30.
	for index := 10; index < 30; index++ {
		send(index)
	}
	time.Sleep(100 * time.Millisecond)
	if events := recorder.Events(); len(events) != 0 {
		t.Fatalf("%d events before the first key frame", len(events))
	}
	// from the key frame on every frame is decoded; the function is given
	// the latest at each interval, so fewer than were sent
	for index := 30; index < 60; index++ {
		send(index)
		time.Sleep(5 * time.Millisecond)
	}
	eventually(t, "the last frame", func() bool {
		events := recorder.Events()
		if len(events) == 0 {
			return false
		}
		picture, err := jpeg.Decode(bytes.NewReader(events[len(events)-1].Body))
		if err != nil {
			t.Fatalf("An event is not a JPEG: %v", err)
		}
		index, valid := barCode(picture)
		return valid && index == 59
	})
	events := recorder.Events()
	if len(events) >= 30 {
		t.Errorf("%d events for 30 frames in 150 ms at one event every 20 ms", len(events))
	}
	previous := -1
	for _, ev := range events {
		picture, err := jpeg.Decode(bytes.NewReader(ev.Body))
		if err != nil {
			t.Fatalf("An event is not a JPEG: %v", err)
		}
		index, valid := barCode(picture)
		if bounds := picture.Bounds(); bounds.Dx() != 1280 || bounds.Dy() != 720 || !valid || index < 30 || index <= previous {
			t.Errorf("A frame of %d×%d with index %d (valid: %v) after index %d", bounds.Dx(), bounds.Dy(), index, valid, previous)
		}
		previous = index
		if ev.ContentType != "image/jpeg" || ev.Method != "rtsp" || ev.Interface != "rtsp" || ev.Name != "door" {
			t.Errorf("Unexpected event: %+v", ev)
		}
		if ev.Fields["media_type"] != "video" || ev.Fields["width"] != 1280 || ev.Fields["height"] != 720 || ev.Fields["url"] != source.url() {
			t.Errorf("Unexpected fields: %v", ev.Fields)
		}
	}
	if call := recorder.Calls()[0]; call.Operation != "frame" {
		t.Errorf("Unexpected call: %+v", call)
	}
	// no new frame: no new event
	count := len(recorder.Events())
	time.Sleep(100 * time.Millisecond)
	if got := len(recorder.Events()); got != count {
		t.Errorf("%d events without a new frame", got-count)
	}
}

func TestAStreamWithoutH264IsTriedAgain(t *testing.T) {
	source := newStation(t, nil, &format.MJPEG{})
	log := &syncWriter{}
	server := startInterface(t, Options{
		Configuration: configuration(t, fmt.Sprintf(`{"rtsp_url": %q, "media_type": "video"}`, source.url())),
		Pipeline:      (&pipelinetest.Recorder{}).Pipeline(),
		Logger:        testLogger(log),
	})
	eventually(t, "two attempts", func() bool { return bytes.Count([]byte(log.String()), []byte("no H.264 video")) >= 2 })
	if server.Connected() {
		t.Error("Connected() to a stream without H.264")
	}
}
