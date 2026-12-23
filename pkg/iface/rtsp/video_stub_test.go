// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

//go:build !openh264

package rtsp

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/format"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline/pipelinetest"
)

// A gateway built without the decoder reads video: it cannot know before a
// session whether the camera sends MJPEG, which it gives, or H.264, which it
// gives only undecoded. A session with H.264 to give as JPEG frames is not a
// stream that went away: it is an error, said once with what to do, and the
// stream is looked at again only now and then.
func TestH264AsJPEGNeedsTheDecoder(t *testing.T) {
	if H264Available {
		t.Fatal("H264Available in a build without the openh264 tag")
	}
	if _, err := NewOpenH264Decoder(); err == nil {
		t.Error("Expected the stand-in decoder to refuse")
	}
	source := newStation(t, nil, &format.H264{PayloadTyp: 96, PacketizationMode: 1})
	log := &syncWriter{}
	server := startInterface(t, Options{
		Configuration:       configuration(t, fmt.Sprintf(`{"rtsp_url": %q, "media_type": "video"}`, source.url())),
		Pipeline:            (&pipelinetest.Recorder{}).Pipeline(),
		Logger:              testLogger(log),
		UnsupportedInterval: 30 * time.Millisecond,
	})
	// the camera is asked again, in case it changes what it sends
	eventually(t, "three looks at the stream", func() bool {
		source.mu.Lock()
		defer source.mu.Unlock()
		return source.describes >= 3
	})
	text := log.String()
	if strings.Count(text, "level=ERROR") != 1 || !strings.Contains(text, "set video_output to h264") || !strings.Contains(text, "it is never called") {
		t.Errorf("Expected the error once, with what to do:\n%s", text)
	}
	// and it is not reported as a stream that keeps going away
	if strings.Contains(text, "connecting again") {
		t.Errorf("Unexpected log:\n%s", text)
	}
	if server.Connected() {
		t.Error("Connected() to H.264 without a decoder")
	}
}
