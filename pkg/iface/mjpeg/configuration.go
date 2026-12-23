// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package mjpeg

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
)

// DefaultProcessingFactor processes every frame.
const DefaultProcessingFactor = 1

// Configuration holds the attributes of an mjpeg interface, with the names
// of README.md.
type Configuration struct {
	// Name is the name of the interface in the configuration.
	Name string `json:"name"`
	// URL is the MJPEG stream to read.
	URL string `json:"url"`
	// ProcessingFactor N gives one frame in every N to the function.
	ProcessingFactor int `json:"processing_factor"`
	// Sink describes where the answers go: its kind and, next to it, the
	// attributes of that kind. Empty for none.
	Sink json.RawMessage `json:"sink"`
}

// NewConfiguration returns the configuration of an interface, which decode
// reads from the configuration file.
func NewConfiguration(decode func(target any) error) (*Configuration, error) {
	configuration := Configuration{ProcessingFactor: DefaultProcessingFactor}
	if err := decode(&configuration); err != nil {
		return nil, fmt.Errorf("invalid mjpeg interface: %w", err)
	}
	if configuration.URL == "" {
		return nil, errors.New("invalid mjpeg interface: url is required")
	}
	parsed, err := url.Parse(configuration.URL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, errors.New("invalid mjpeg interface: url must be an http or https URL")
	}
	if configuration.ProcessingFactor < 1 {
		return nil, errors.New("invalid mjpeg interface: processing_factor must be >= 1")
	}
	if configuration.Name == "" {
		configuration.Name = Kind
	}
	return &configuration, nil
}
