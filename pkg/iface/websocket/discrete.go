// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package websocket

import "sync"

// latestMessage holds the last message of a client in the discrete mode:
// each message replaces the one before it, and the latest is due once.
type latestMessage struct {
	mu   sync.Mutex
	data []byte
	new  bool
}

// Push replaces the message held. It keeps data.
func (l *latestMessage) Push(data []byte) {
	l.mu.Lock()
	l.data, l.new = data, true
	l.mu.Unlock()
}

// Snapshot returns the message when it arrived since the last snapshot and
// is not empty, else nil.
func (l *latestMessage) Snapshot() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.new || len(l.data) == 0 {
		return nil
	}
	l.new = false
	return l.data
}
