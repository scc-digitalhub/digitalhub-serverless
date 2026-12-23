// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package webhook is the sink that sends each answer of a function as an HTTP
// request.
package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"
)

// Kind is the kind of the sink.
const Kind = "webhook"

// Configuration for Webhook sink
type Configuration struct {
	URL        string            `json:"url"`
	Method     string            `json:"method,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	Timeout    int               `json:"timeout,omitempty"`    // seconds
	MaxRetries int               `json:"maxRetries,omitempty"` // max retry attempts
	RetryDelay int               `json:"retryDelay,omitempty"` // seconds between retries
}

// Sink implements HTTP webhook client
type Sink struct {
	logger        *slog.Logger
	configuration *Configuration
	client        *http.Client
}

// New returns the sink that attributes describe.
func New(attributes json.RawMessage, logger *slog.Logger) (*Sink, error) {
	config := &Configuration{
		Method:     "POST",
		Timeout:    10,
		MaxRetries: 3,
		RetryDelay: 1,
		Headers:    make(map[string]string),
	}
	if err := json.Unmarshal(attributes, config); err != nil {
		return nil, fmt.Errorf("failed to parse webhook sink configuration: %w", err)
	}
	if config.URL == "" {
		return nil, errors.New("webhook url is required")
	}
	if config.Timeout < 0 || config.MaxRetries < 0 || config.RetryDelay < 0 {
		return nil, errors.New("webhook timeout, maxRetries and retryDelay must not be negative")
	}

	client := &http.Client{
		Timeout: time.Duration(config.Timeout) * time.Second,
	}

	return &Sink{
		logger:        logger,
		configuration: config,
		client:        client,
	}, nil
}

// Start starts the webhook sink (no-op for webhook)
func (s *Sink) Start() error {
	return nil
}

// Stop stops the webhook sink: it lets go of its idle connections.
func (s *Sink) Stop(ctx context.Context) error {
	s.client.CloseIdleConnections()
	return nil
}

// Write sends data to the webhook. It gives up when ctx is done, also between
// two attempts.
func (s *Sink) Write(ctx context.Context, data []byte, metadata map[string]any) error {
	var lastErr error

	for attempt := 0; attempt <= s.configuration.MaxRetries; attempt++ {
		if attempt > 0 {
			s.logger.Debug("Retrying webhook request", "attempt", attempt)
			select {
			case <-ctx.Done():
				return fmt.Errorf("webhook given up after %d attempts: %w", attempt, lastErr)
			case <-time.After(time.Duration(s.configuration.RetryDelay) * time.Second):
			}
		}

		req, err := http.NewRequestWithContext(ctx, s.configuration.Method, s.configuration.URL, bytes.NewReader(data))
		if err != nil {
			// neither the method nor the URL changes between attempts
			return fmt.Errorf("failed to create request: %w", err)
		}

		// Set headers
		for key, value := range s.configuration.Headers {
			req.Header.Set(key, value)
		}

		// Default content type if not specified
		if req.Header.Get("Content-Type") == "" {
			req.Header.Set("Content-Type", "application/octet-stream")
		}

		resp, err := s.client.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("failed to send request: %w", err)
			if ctx.Err() != nil {
				return lastErr
			}
			continue
		}

		resp.Body.Close()

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}

		lastErr = fmt.Errorf("webhook returned status %d", resp.StatusCode)
	}

	return fmt.Errorf("webhook failed after %d attempts: %w", s.configuration.MaxRetries+1, lastErr)
}

// Kind returns the sink type
func (s *Sink) Kind() string {
	return Kind
}
