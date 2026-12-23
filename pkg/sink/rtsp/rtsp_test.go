// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package rtsp

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"strings"
	"testing"
)

func picture(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x * 3), G: uint8(y * 5), B: 128, A: 255})
		}
	}
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}

func TestAFrameThatNeedsNoCroppingIsNotDecoded(t *testing.T) {
	frame := picture(t, 64, 48)
	valid, err := ensureJPEGDimensionsValid(frame)
	if err != nil {
		t.Fatal(err)
	}
	if &valid[0] != &frame[0] || len(valid) != len(frame) {
		t.Error("A frame of 64×48 was not passed on as it is")
	}
	// Only the header is read: a frame whose picture data is cut short has
	// its dimensions all the same. Decoding it would fail.
	cut := frame[:len(frame)-len(frame)/3]
	if _, err := jpeg.Decode(bytes.NewReader(cut)); err == nil {
		t.Fatal("The cut frame decodes: it does not test anything")
	}
	if _, err := ensureJPEGDimensionsValid(cut); err != nil {
		t.Errorf("A frame of valid dimensions was decoded in full: %v", err)
	}
}

func TestAFrameIsCroppedToMultiplesOfEight(t *testing.T) {
	cropped, err := ensureJPEGDimensionsValid(picture(t, 86, 61))
	if err != nil {
		t.Fatal(err)
	}
	header, err := jpeg.DecodeConfig(bytes.NewReader(cropped))
	if err != nil || header.Width != 80 || header.Height != 56 {
		t.Errorf("An 86×61 frame became %d×%d (%v), want 80×56", header.Width, header.Height, err)
	}
	for name, frame := range map[string][]byte{"not a JPEG": []byte("not a jpeg"), "smaller than 8×8": picture(t, 7, 20), "empty": nil} {
		if _, err := ensureJPEGDimensionsValid(frame); err == nil {
			t.Errorf("Expected a frame that is %s to be refused", name)
		}
	}
}

func TestTheUDPPortOfRTP(t *testing.T) {
	for attributes, want := range map[string]int{
		`{"kind": "rtsp"}`:                   DefaultRTPPort,
		`{"kind": "rtsp", "rtp_port": 9000}`: 9000,
		// TCP only
		`{"kind": "rtsp", "rtp_port": 0}`: 0,
	} {
		created, err := New(json.RawMessage(attributes), nil)
		if err != nil {
			t.Fatalf("New(%s): %v", attributes, err)
		}
		if got := *created.configuration.RTPPort; got != want {
			t.Errorf("rtp_port of %s = %d, want %d", attributes, got, want)
		}
	}
	// RTCP is on the next port, and RTP on an even one
	for _, attributes := range []string{`{"kind": "rtsp", "rtp_port": 9001}`, `{"kind": "rtsp", "rtp_port": -2}`, `{"kind": "rtsp", "rtp_port": 65536}`} {
		if _, err := New(json.RawMessage(attributes), nil); err == nil || !strings.Contains(err.Error(), "rtp_port") {
			t.Errorf("New(%s) = %v, want an error about rtp_port", attributes, err)
		}
	}
}
