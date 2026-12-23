/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/

package openinference

import (
	"errors"
	"fmt"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
)

const (
	DefaultRESTPort     = 8080
	DefaultGRPCPort     = 9000
	DefaultModelName    = "model"
	DefaultModelVersion = "1"
)

// TensorDef defines the shape and data type of a tensor
type TensorDef struct {
	Name     string  `json:"name"`
	DataType string  `json:"datatype"`
	Shape    []int64 `json:"shape"`
	// Affine quantization params, for quantized models (int8/uint8): a client
	// receiving int8 cannot map the values back to reals without them. Per-axis
	// quantization yields more than one entry, indexed by QuantizedDimension.
	Scale              []float64 `json:"scale"`
	ZeroPoint          []int64   `json:"zero_point"`
	QuantizedDimension int64     `json:"quantized_dimension"`
}

// tensorDefs converts the tensors a workload reports about its model.
func tensorDefs(tensors []core.TensorDef) []TensorDef {
	defs := make([]TensorDef, len(tensors))
	for i, t := range tensors {
		defs[i] = TensorDef{
			Name: t.Name, DataType: t.Datatype, Shape: t.Shape,
			Scale: t.Scale, ZeroPoint: t.ZeroPoint, QuantizedDimension: t.QuantizedDimension,
		}
	}
	return defs
}

// Configuration holds the attributes of an openinference interface, with the
// names of README.md.
type Configuration struct {
	// Name is the name of the interface in the configuration.
	Name string `json:"name"`

	// Server configuration
	RESTPort   int  `json:"rest_port"`
	GRPCPort   int  `json:"grpc_port"`
	EnableREST bool `json:"enable_rest"`
	EnableGRPC bool `json:"enable_grpc"`

	// Model configuration
	ModelName    string `json:"model_name"`
	ModelVersion string `json:"model_version"`

	// Tensor definitions
	InputTensors  []TensorDef `json:"input_tensors"`
	OutputTensors []TensorDef `json:"output_tensors"`

	// In front of a server workload, which is relayed to: Translate serves
	// gRPC in front of a workload that has the REST API only, and Validate
	// checks the tensors of a request before it is relayed.
	Translate bool `json:"translate"`
	Validate  bool `json:"validate"`
}

// NewConfiguration returns the configuration of an interface: the defaults,
// then what decode reads from the configuration file into it.
func NewConfiguration(decode func(target any) error) (*Configuration, error) {
	configuration := Configuration{
		RESTPort:     DefaultRESTPort,
		GRPCPort:     DefaultGRPCPort,
		EnableREST:   true,
		EnableGRPC:   true,
		ModelName:    DefaultModelName,
		ModelVersion: DefaultModelVersion,
	}
	if err := decode(&configuration); err != nil {
		return nil, fmt.Errorf("invalid openinference interface: %w", err)
	}
	if !configuration.EnableREST && !configuration.EnableGRPC {
		return nil, errors.New("invalid openinference interface: at least one of enable_rest or enable_grpc must be true")
	}
	if configuration.ModelName == "" {
		return nil, errors.New("invalid openinference interface: model_name is required")
	}
	if configuration.Name == "" {
		configuration.Name = Kind
	}
	return &configuration, nil
}
