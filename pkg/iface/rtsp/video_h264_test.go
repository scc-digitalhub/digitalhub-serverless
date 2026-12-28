// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

//go:build openh264

package rtsp

import (
	"bytes"
	"fmt"
	"image/jpeg"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/format"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline/pipelinetest"
)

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
	if call := recorder.Calls()[0]; call.Operation != "process door" {
		t.Errorf("Unexpected call: %+v", call)
	}
	// no new frame: no new event
	count := len(recorder.Events())
	time.Sleep(100 * time.Millisecond)
	if got := len(recorder.Events()); got != count {
		t.Errorf("%d events without a new frame", got-count)
	}
}

// The decoder starts at a key frame too: a stream that has none since the
// session began gives no frame, and that is said in the log.
func TestDecodingWaitsForAKeyFrameAndSaysSo(t *testing.T) {
	defer func(wait, reminder time.Duration) { keyFrameWait, keyFrameReminder = wait, reminder }(keyFrameWait, keyFrameReminder)
	keyFrameWait, keyFrameReminder = 30*time.Millisecond, time.Hour
	frames, sps, pps := accessUnits(t, syntheticVideo)
	video := &format.H264{PayloadTyp: 96, SPS: sps, PPS: pps, PacketizationMode: 1}
	reader, err := newDecodedSource(video)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.close()
	log := &syncWriter{}
	reader.setLogger(testLogger(log))
	stream := newFakeH264(t, video)
	// frames 10 to 19 need the key frame before them, which was not seen
	stream.send(reader, frames[10]...)
	time.Sleep(50 * time.Millisecond)
	for _, frame := range frames[11:20] {
		stream.send(reader, frame...)
	}
	if reader.emit() != nil {
		t.Error("A frame without a key frame to decode it from")
	}
	if text := log.String(); strings.Count(text, "level=WARN") != 1 || !strings.Contains(text, "no key frame since the session began") {
		t.Errorf("Expected one warning:\n%s", text)
	}
	// frame 30 is a key frame
	stream.send(reader, frames[30]...)
	if ready := reader.emit(); ready == nil || ready.contentType != "image/jpeg" {
		t.Errorf("No frame after the key frame: %+v", ready)
	}
}
