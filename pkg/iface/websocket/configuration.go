// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"errors"
	"fmt"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/media"
)

// Defaults of the interface.
const (
	DefaultChunkBytes         = 160000
	DefaultMaxBytes           = media.DefaultMaxBytes
	DefaultTrimBytes          = media.DefaultTrimBytes
	DefaultProcessingInterval = 2000
	DefaultIsStream           = false
)

// Configuration holds the attributes of a websocket interface, with the
// names of README.md.
type Configuration struct {
	// Name is the name of the interface in the configuration.
	Name string `json:"name"`
	// WebSocketAddr is where to listen, for example ":9001".
	WebSocketAddr string `json:"websocket_addr"`
	// ChunkBytes, MaxBytes and TrimBytes shape the window of the stream mode:
	// see media.Window.
	ChunkBytes int `json:"chunk_bytes"`
	MaxBytes   int `json:"max_bytes"`
	TrimBytes  int `json:"trim_bytes"`
	// ProcessingInterval is how often the function is given what a client
	// sent, in milliseconds.
	ProcessingInterval int `json:"processing_interval"`
	// IsStream selects the stream mode: what a client sends is one stream of
	// bytes, and the function is given its latest window. Otherwise each
	// message stands for itself, and the function is given the latest one.
	IsStream bool `json:"is_stream"`
	// MaxClients bounds the clients connected at the same time. Zero leaves
	// it to the gateway, which allows as many as the workload takes calls.
	MaxClients int `json:"max_clients"`
}

// NewConfiguration returns the configuration of an interface, which decode
// reads from the configuration file.
func NewConfiguration(decode func(target any) error) (*Configuration, error) {
	configuration := Configuration{
		ChunkBytes:         DefaultChunkBytes,
		MaxBytes:           DefaultMaxBytes,
		TrimBytes:          DefaultTrimBytes,
		ProcessingInterval: DefaultProcessingInterval,
		IsStream:           DefaultIsStream,
	}
	if err := decode(&configuration); err != nil {
		return nil, fmt.Errorf("invalid websocket interface: %w", err)
	}
	if configuration.WebSocketAddr == "" {
		return nil, errors.New("invalid websocket interface: websocket_addr is required")
	}
	if configuration.IsStream {
		if _, err := media.NewWindow(configuration.ChunkBytes, configuration.MaxBytes, configuration.TrimBytes); err != nil {
			return nil, fmt.Errorf("invalid websocket interface: %w", err)
		}
	}
	if configuration.ProcessingInterval < 1 {
		return nil, errors.New("invalid websocket interface: processing_interval must be positive")
	}
	if configuration.MaxClients < 0 {
		return nil, errors.New("invalid websocket interface: max_clients must not be negative")
	}
	if configuration.Name == "" {
		configuration.Name = Kind
	}
	return &configuration, nil
}
