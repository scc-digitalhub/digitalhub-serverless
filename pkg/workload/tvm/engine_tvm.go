//go:build tvm

/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/

package tvm

import (
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/workload/tvm/tvmrelax"
)

// Available reports whether this gateway can run TVM models.
const Available = true

// relaxEngine adapts the Relax VM binding to Engine.
type relaxEngine struct {
	model *tvmrelax.Model
}

// NewEngine loads a model into the Relax VM. It must be called on the thread
// that will run the inferences.
func NewEngine(modelPath, entry, backend string) (Engine, error) {
	model, err := tvmrelax.LoadWithBackend(modelPath, entry, backend)
	if err != nil {
		return nil, err
	}
	return &relaxEngine{model: model}, nil
}

func (e *relaxEngine) Infer(inputs []Tensor) ([]Tensor, error) {
	in := make([]tvmrelax.Tensor, len(inputs))
	for i, t := range inputs {
		in[i] = tvmrelax.Tensor{Shape: t.Shape, Code: t.Code, Bits: t.Bits, Data: t.Data}
	}
	out, err := e.model.Infer(in)
	if err != nil {
		return nil, err
	}
	outputs := make([]Tensor, len(out))
	for i, t := range out {
		outputs[i] = Tensor{Shape: t.Shape, Code: t.Code, Bits: t.Bits, Data: t.Data}
	}
	return outputs, nil
}

func (e *relaxEngine) Close() { e.model.Close() }
