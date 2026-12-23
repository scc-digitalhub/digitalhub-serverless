// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

//go:build !openh264

package rtsp

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bluenviron/gortsplib/v5/pkg/format"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline/pipelinetest"
)

// A gateway built without the decoder reads video: it cannot know before a
// session whether the camera sends MJPEG, which it gives, or H.264, which it
// gives only undecoded. A session with H.264 to give as JPEG frames says what
// to do, and is tried again.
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
		Configuration: configuration(t, fmt.Sprintf(`{"rtsp_url": %q, "media_type": "video"}`, source.url())),
		Pipeline:      (&pipelinetest.Recorder{}).Pipeline(),
		Logger:        testLogger(log),
	})
	eventually(t, "two attempts", func() bool { return strings.Count(log.String(), "set video_output to h264") >= 2 })
	if server.Connected() {
		t.Error("Connected() to H.264 without a decoder")
	}
}
