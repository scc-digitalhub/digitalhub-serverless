//go:build !tvm

/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/

package tvm

import "errors"

// Available reports whether this gateway can run TVM models.
const Available = false

// NewEngine fails: the Relax VM is linked in only with the tvm build tag,
// which needs cgo and TVM's runtime libraries.
func NewEngine(string, string, string) (Engine, error) {
	return nil, errors.New("this gateway was built without TVM: use a build with the tvm tag")
}
