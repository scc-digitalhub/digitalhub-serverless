/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/

package extproc

import (
	"errors"
	"fmt"
)

// Configuration holds the attributes of an extproc interface, with the names
// of README.md.
type Configuration struct {
	// Name is the name of the interface in the configuration.
	Name string       `json:"name"`
	Type OperatorType `json:"type"`
	Port int          `json:"port"`
	// GracefulShutdownTimeout is in seconds.
	GracefulShutdownTimeout int    `json:"gracefulShutdownTimeout,omitempty"`
	MaxConcurrentStreams    uint32 `json:"maxConcurrentStreams,omitempty"`
	// ProcessingOptions, when given, replace the defaults as a whole: an
	// option that is left out is off, or zero.
	ProcessingOptions *ProcessingOptions `json:"processingOptions"`
}

type OperatorType string

const (
	OperatorTypePre     OperatorType = "preprocessor"
	OperatorTypePost    OperatorType = "postprocessor"
	OperatorTypeWrap    OperatorType = "wrapprocessor"
	OperatorTypeObserve OperatorType = "observeprocessor"
)

// NewConfiguration returns the configuration of an interface, which decode
// reads from the configuration file.
func NewConfiguration(decode func(target any) error) (*Configuration, error) {
	configuration := Configuration{}
	if err := decode(&configuration); err != nil {
		return nil, fmt.Errorf("invalid extproc interface: %w", err)
	}
	switch configuration.Type {
	case OperatorTypePre, OperatorTypePost, OperatorTypeWrap, OperatorTypeObserve:
	case "":
		return nil, errors.New("invalid extproc interface: type is required")
	default:
		return nil, fmt.Errorf("invalid extproc interface: unknown type %q", configuration.Type)
	}
	if configuration.Port == 0 {
		return nil, errors.New("invalid extproc interface: port is required")
	}
	if configuration.ProcessingOptions == nil {
		configuration.ProcessingOptions = NewDefaultOptions()
	}
	if configuration.Name == "" {
		configuration.Name = Kind
	}
	return &configuration, nil
}
