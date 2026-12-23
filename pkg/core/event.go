// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"crypto/rand"
	"encoding/hex"
)

// NewEventID returns an identifier for an event: 128 random bits, in
// hexadecimal.
func NewEventID() string {
	var id [16]byte
	rand.Read(id[:]) // nolint: errcheck
	return hex.EncodeToString(id[:])
}

// InvalidInputError is returned by a workload for an event it cannot process
// because of its content, as opposed to a failure while processing it. An
// interface answers it as a mistake of the client: 400, INVALID_ARGUMENT.
type InvalidInputError struct {
	Err error
}

func (e *InvalidInputError) Error() string { return e.Err.Error() }
func (e *InvalidInputError) Unwrap() error { return e.Err }
