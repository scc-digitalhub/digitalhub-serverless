// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package media

import (
	"strings"
	"testing"
)

func window(t *testing.T, chunk, maximum, trim int) *Window {
	t.Helper()
	created, err := NewWindow(chunk, maximum, trim)
	if err != nil {
		t.Fatal(err)
	}
	return created
}

func TestWindowIsDueAfterAChunk(t *testing.T) {
	w := window(t, 4, 32, 4)
	if got := w.Snapshot(); got != nil {
		t.Errorf("An empty window gave %q", got)
	}
	w.Push([]byte("ab"))
	if got := w.Snapshot(); got != nil {
		t.Errorf("Half a chunk gave %q", got)
	}
	w.Push([]byte("cd"))
	if got := w.Snapshot(); string(got) != "abcd" {
		t.Errorf("Snapshot = %q, want abcd", got)
	}
	// nothing new: nothing due
	if got := w.Snapshot(); got != nil {
		t.Errorf("A second snapshot gave %q", got)
	}
	// less than a chunk of new bytes is not due either, and is not lost
	w.Push([]byte("ef"))
	if got := w.Snapshot(); got != nil {
		t.Errorf("Half a new chunk gave %q", got)
	}
	w.Push([]byte("gh"))
	if got := w.Snapshot(); string(got) != "abcdefgh" {
		t.Errorf("Snapshot = %q, want abcdefgh", got)
	}
}

func TestWindowTakesSeveralChunksOfOnePush(t *testing.T) {
	w := window(t, 4, 32, 4)
	w.Push([]byte("abcdefghij"))
	if got := w.Snapshot(); string(got) != "abcdefgh" {
		t.Errorf("Snapshot = %q, want the two whole chunks", got)
	}
	w.Push([]byte("kl"))
	if got := w.Snapshot(); string(got) != "abcdefghijkl" {
		t.Errorf("Snapshot = %q, want the rest joined to what was left over", got)
	}
}

func TestWindowRolls(t *testing.T) {
	w := window(t, 4, 8, 4)
	w.Push([]byte("abcd"))
	w.Push([]byte("efgh"))
	if got := w.Snapshot(); string(got) != "abcdefgh" {
		t.Errorf("Snapshot = %q", got)
	}
	w.Push([]byte("ijkl"))
	if got := w.Snapshot(); string(got) != "efghijkl" {
		t.Errorf("Snapshot = %q, want the oldest chunk gone", got)
	}
}

func TestWindowStaysBoundedWhateverTheTrim(t *testing.T) {
	// a trim smaller than a chunk: one trim per chunk would let it grow
	w := window(t, 8, 16, 1)
	for range 100 {
		w.Push([]byte("01234567"))
	}
	if got := w.Snapshot(); len(got) > 16 {
		t.Errorf("The window holds %d bytes, over its maximum of 16", len(got))
	}
}

func TestWindowDoesNotKeepWhatItIsGiven(t *testing.T) {
	w := window(t, 2, 8, 2)
	data := []byte("ab")
	w.Push(data)
	data[0] = 'X'
	snapshot := w.Snapshot()
	if string(snapshot) != "ab" {
		t.Errorf("Snapshot = %q, want ab", snapshot)
	}
	// and a snapshot is the caller's
	snapshot[0] = 'Y'
	w.Push([]byte("cd"))
	if got := w.Snapshot(); string(got) != "abcd" {
		t.Errorf("Snapshot = %q, want abcd", got)
	}
}

func TestWindowRefusesSizesThatCannotWork(t *testing.T) {
	for name, sizes := range map[string][3]int{
		"chunk_bytes": {0, 8, 4},
		"max_bytes":   {4, 0, 0},
		// nothing to trim: the window would grow for ever
		"trim_bytes (0)": {4, 8, 0},
		// more than there is: the oldest bytes cannot be cut
		"trim_bytes (9)": {4, 8, 9},
	} {
		_, err := NewWindow(sizes[0], sizes[1], sizes[2])
		if err == nil || !strings.Contains(err.Error(), strings.Fields(name)[0]) {
			t.Errorf("NewWindow(%v) = %v, want an error about %s", sizes, err, name)
		}
	}
	// the defaults of the interfaces
	if _, err := NewWindow(160000, DefaultMaxBytes, DefaultTrimBytes); err != nil {
		t.Error(err)
	}
}
