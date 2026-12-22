// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"testing"
)

func TestSplitAnnexB(t *testing.T) {
	stream := []byte{
		0, 0, 0, 1, 0x09, 0xf0, // access unit delimiter, 4-byte start code
		0, 0, 1, 0x67, 0x42, // parameter set, 3-byte start code
		0, 0, 0, 1, 0x65, 0x88, 0x00, 0x80, // slice whose payload contains a zero
		0, 0, 1, 0x41, 0x9a, // last unit, to the end of the stream
	}
	expected := [][]byte{{0x09, 0xf0}, {0x67, 0x42}, {0x65, 0x88, 0x00, 0x80}, {0x41, 0x9a}}
	units := splitAnnexB(stream)
	if len(units) != len(expected) {
		t.Fatalf("Expected %d NAL units, got %d: %x", len(expected), len(units), units)
	}
	for index := range expected {
		if !bytes.Equal(units[index], expected[index]) {
			t.Errorf("NAL unit %d: expected %x, got %x", index, expected[index], units[index])
		}
	}
	if units := splitAnnexB([]byte{1, 2, 3}); len(units) != 0 {
		t.Errorf("Expected no NAL unit without a start code, got %x", units)
	}
}
