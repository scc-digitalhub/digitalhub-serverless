// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

//go:build !openh264

package rtsp

import (
	"errors"
	"testing"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline/pipelinetest"
)

// A gateway built without the decoder says so when it is configured, not
// when the first frame arrives.
func TestVideoNeedsTheDecoder(t *testing.T) {
	if H264Available {
		t.Fatal("H264Available in a build without the openh264 tag")
	}
	_, err := New(Options{
		Configuration: configuration(t, `{"rtsp_url": "rtsp://camera/stream", "media_type": "video"}`),
		Pipeline:      (&pipelinetest.Recorder{}).Pipeline(),
	})
	if !errors.Is(err, ErrNoH264) {
		t.Errorf("New = %v, want ErrNoH264", err)
	}
	if _, err := NewOpenH264Decoder(); err == nil {
		t.Error("Expected the stand-in decoder to refuse")
	}
}
