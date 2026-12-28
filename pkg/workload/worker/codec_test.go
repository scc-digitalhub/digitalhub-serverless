// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package worker

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

type vector struct {
	Name     string         `json:"name"`
	From     string         `json:"from"`
	Header   map[string]any `json:"header"`
	BodyHex  string         `json:"body_hex"`
	FrameHex string         `json:"frame_hex"`
}

func loadVectors(t *testing.T) []vector {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "spec", "worker-protocol-vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Frames []vector `json:"frames"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	return file.Frames
}

func TestSpecificationVectors(t *testing.T) {
	for _, v := range loadVectors(t) {
		frame, _ := hex.DecodeString(v.FrameHex)
		expectedBody, _ := hex.DecodeString(v.BodyHex)
		header, body, err := readFrame(bytes.NewReader(frame), DefaultMaxFrameSize)
		if err != nil {
			t.Errorf("%s: %v", v.Name, err)
			continue
		}
		var decoded map[string]any
		if err := json.Unmarshal(header, &decoded); err != nil || !reflect.DeepEqual(decoded, v.Header) {
			t.Errorf("%s: header mismatch: %s", v.Name, header)
		}
		if !bytes.Equal(body, expectedBody) {
			t.Errorf("%s: body mismatch", v.Name)
		}
		// writing the same header and body gives a frame that reads back the same
		var written bytes.Buffer
		if _, err := writeFrame(&written, v.Header, expectedBody); err != nil {
			t.Fatal(err)
		}
		again, bodyAgain, err := readFrame(&written, DefaultMaxFrameSize)
		if err != nil {
			t.Fatal(err)
		}
		var decodedAgain map[string]any
		json.Unmarshal(again, &decodedAgain) // nolint: errcheck
		if !reflect.DeepEqual(decodedAgain, v.Header) || !bytes.Equal(bodyAgain, expectedBody) {
			t.Errorf("%s: round trip mismatch", v.Name)
		}
		if v.From == "worker" {
			if _, err := decodeHeader(header); err != nil {
				t.Errorf("%s: %v", v.Name, err)
			}
		}
	}
}

func TestReadFrameRejectsInvalidFrames(t *testing.T) {
	for name, frame := range map[string][]byte{
		"no header":        {0, 0, 0, 0, 0, 0, 0, 0},
		"truncated header": {0, 0, 0, 9, 0, 0, 0, 0, '{'},
		"truncated body":   {0, 0, 0, 2, 0, 0, 0, 9, '{', '}', 'x'},
	} {
		if _, _, err := readFrame(bytes.NewReader(frame), DefaultMaxFrameSize); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	var large bytes.Buffer
	writeFrame(&large, map[string]string{"t": "event"}, make([]byte, 1000)) // nolint: errcheck
	if _, _, err := readFrame(&large, 100); !errors.Is(err, ErrFrame) {
		t.Errorf("Expected a frame over the limit to be rejected, got %v", err)
	}
	if _, _, err := readFrame(bytes.NewReader(nil), DefaultMaxFrameSize); err != io.EOF {
		t.Errorf("Expected EOF at the end of the stream, got %v", err)
	}
	for _, header := range []string{`[]`, `{}`, `{"t": 3}`, `not json`} {
		if _, err := decodeHeader([]byte(header)); !errors.Is(err, ErrFrame) {
			t.Errorf("%s: expected an invalid header, got %v", header, err)
		}
	}
}

// TestFramesRoundTripThroughPython checks the Go codec against the Python
// one: random frames written by Go are read and written back by Python.
func TestFramesRoundTripThroughPython(t *testing.T) {
	python := testPython(t)
	generator := rand.New(rand.NewSource(1))
	type sent struct {
		header map[string]any
		body   []byte
	}
	var frames []sent
	var input bytes.Buffer
	alphabet := []rune("abcXYZ019 _-/:\"\\\n\tàü€日本")
	text := func() string {
		runes := make([]rune, generator.Intn(40))
		for index := range runes {
			runes[index] = alphabet[generator.Intn(len(alphabet))]
		}
		return string(runes)
	}
	for range 300 {
		header := map[string]any{
			"t": "event", "id": text(), "path": text(), "ts": float64(generator.Int63n(1 << 50)),
			"has_body": generator.Intn(2) == 0, "headers": map[string]any{text(): text()},
			"fields": map[string]any{"n": float64(generator.Intn(1000)), "s": text()},
		}
		size := 0
		switch generator.Intn(4) {
		case 1:
			size = generator.Intn(64)
		case 2:
			size = generator.Intn(70000)
		case 3:
			size = generator.Intn(300000)
		}
		body := make([]byte, size)
		generator.Read(body)
		frames = append(frames, sent{header, body})
		if _, err := writeFrame(&input, header, body); err != nil {
			t.Fatal(err)
		}
	}
	// read each frame from standard input and write it back re-encoded
	script := `
import struct, sys
from dhserverless import protocol
source, sink = sys.stdin.buffer, sys.stdout.buffer
while True:
    prefix = source.read(8)
    if not prefix:
        break
    header_length, body_length = protocol.decode_lengths(prefix)
    header = protocol.decode_header(source.read(header_length))
    sink.write(protocol.encode(header, source.read(body_length)))
`
	command := exec.Command(python, "-c", script)
	command.Env = append(os.Environ(), "PYTHONPATH="+pythonPackageDir(t))
	command.Stdin = &input
	command.Stderr = os.Stderr
	output, err := command.Output()
	if err != nil {
		t.Fatalf("Python failed: %v", err)
	}
	reader := bytes.NewReader(output)
	for index, expected := range frames {
		header, body, err := readFrame(reader, DefaultMaxFrameSize)
		if err != nil {
			t.Fatalf("Frame %d: %v", index, err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(header, &decoded); err != nil || !reflect.DeepEqual(decoded, expected.header) {
			t.Fatalf("Frame %d: header changed:\n%v\n%s", index, expected.header, header)
		}
		if !bytes.Equal(body, expected.body) {
			t.Fatalf("Frame %d: body of %d bytes changed", index, len(expected.body))
		}
	}
	if reader.Len() != 0 {
		t.Errorf("%d unexpected bytes after the last frame", reader.Len())
	}
}

// pythonPackageDir is the directory that holds the dhserverless package.
func pythonPackageDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(filepath.Join("..", "..", "..", "py"))
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// testPython finds an interpreter for the tests that run the Python worker.
func testPython(t *testing.T) string {
	t.Helper()
	if python := os.Getenv("DH_TEST_PYTHON"); python != "" {
		return python
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3 on PATH")
	}
	return python
}
