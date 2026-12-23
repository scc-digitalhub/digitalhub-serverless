// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package websocket is the sink that sends each answer of a function as one
// message on a WebSocket connection the gateway opens, and opens again when
// it is lost.
package websocket

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Kind is the kind of the sink.
const Kind = "websocket"

// reconnectInterval is how often a lost connection is tried again.
const reconnectInterval = 5 * time.Second

// Configuration for WebSocket sink
type Configuration struct {
	URL         string `json:"url"`
	MessageType string `json:"messageType,omitempty"` // "text" or "binary"
	Timeout     int    `json:"timeout,omitempty"`     // seconds
}

// Sink implements WebSocket client
type Sink struct {
	logger        *slog.Logger
	configuration *Configuration
	conn          *websocket.Conn
	connMux       sync.RWMutex
	// writeMux lets one message out at a time: a connection takes one writer
	writeMux sync.Mutex
	stopChan chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
	// dialing ends when the sink stops
	dialCtx    context.Context
	dialCancel context.CancelFunc

	// ReconnectInterval is how often a lost connection is tried again. Set
	// it before Start; the default is five seconds.
	ReconnectInterval time.Duration
}

// New returns the sink that attributes describe. It is not started.
func New(attributes json.RawMessage, logger *slog.Logger) (*Sink, error) {
	config := &Configuration{
		MessageType: "binary",
		Timeout:     10,
	}
	if err := json.Unmarshal(attributes, config); err != nil {
		return nil, fmt.Errorf("failed to parse websocket sink configuration: %w", err)
	}
	if config.URL == "" {
		return nil, errors.New("websocket url is required")
	}
	if config.MessageType != "text" && config.MessageType != "binary" {
		return nil, fmt.Errorf("invalid message type: %s (must be 'text' or 'binary')", config.MessageType)
	}
	if config.Timeout < 0 {
		return nil, errors.New("websocket timeout must not be negative")
	}
	dialCtx, dialCancel := context.WithCancel(context.Background())
	return &Sink{
		logger:            logger,
		configuration:     config,
		stopChan:          make(chan struct{}),
		dialCtx:           dialCtx,
		dialCancel:        dialCancel,
		ReconnectInterval: reconnectInterval,
	}, nil
}

// Start opens the connection. A destination that is not there yet does not
// fail the start: the connection is tried again until it is, and what is
// written meanwhile is refused.
func (s *Sink) Start() error {
	if err := s.connect(); err != nil {
		s.logger.Warn("WebSocket sink is not connected yet, it keeps trying", "error", err.Error())
	} else {
		s.logger.Info("WebSocket sink connected")
	}

	// Start connection manager
	s.wg.Add(1)
	go s.manageConnection()

	return nil
}

// Stop stops the WebSocket sink
func (s *Sink) Stop(ctx context.Context) error {
	s.stopOnce.Do(func() { close(s.stopChan) })
	s.dialCancel()

	s.connMux.Lock()
	if s.conn != nil {
		// tell the other end, without waiting for it
		s.conn.WriteControl(websocket.CloseMessage, // nolint: errcheck
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		s.conn.Close()
		s.conn = nil
	}
	s.connMux.Unlock()

	s.wg.Wait()

	return nil
}

// Write sends data to the WebSocket
func (s *Sink) Write(ctx context.Context, data []byte, metadata map[string]any) error {
	s.writeMux.Lock()
	defer s.writeMux.Unlock()

	s.connMux.RLock()
	conn := s.conn
	s.connMux.RUnlock()

	if conn == nil {
		return errors.New("websocket not connected")
	}

	messageType := websocket.BinaryMessage
	if s.configuration.MessageType == "text" {
		messageType = websocket.TextMessage
	}

	// a destination that stopped reading must not hold the function back
	// for ever
	deadline := time.Time{}
	if s.configuration.Timeout > 0 {
		deadline = time.Now().Add(time.Duration(s.configuration.Timeout) * time.Second)
	}
	if contextDeadline, ok := ctx.Deadline(); ok && (deadline.IsZero() || contextDeadline.Before(deadline)) {
		deadline = contextDeadline
	}
	conn.SetWriteDeadline(deadline) // nolint: errcheck
	// and when the caller gives up, so does a write that is under way
	stop := context.AfterFunc(ctx, func() {
		conn.UnderlyingConn().SetWriteDeadline(time.Now()) // nolint: errcheck
	})
	defer stop()

	if err := conn.WriteMessage(messageType, data); err != nil {
		s.logger.Warn("Failed to write to websocket", "error", err.Error())
		// Trigger reconnection
		s.drop(conn)
		return err
	}

	return nil
}

// Kind returns the sink type
func (s *Sink) Kind() string {
	return Kind
}

// Connected tells whether the sink has a connection now.
func (s *Sink) Connected() bool {
	s.connMux.RLock()
	defer s.connMux.RUnlock()
	return s.conn != nil
}

// drop closes conn and forgets it, if it is still the connection of the sink.
func (s *Sink) drop(conn *websocket.Conn) {
	s.connMux.Lock()
	if s.conn == conn {
		s.conn = nil
	}
	s.connMux.Unlock()
	conn.Close()
}

// connect establishes a WebSocket connection
func (s *Sink) connect() error {
	dialer := websocket.Dialer{
		HandshakeTimeout: time.Duration(s.configuration.Timeout) * time.Second,
	}

	conn, _, err := dialer.DialContext(s.dialCtx, s.configuration.URL, nil)
	if err != nil {
		return fmt.Errorf("failed to connect to websocket: %w", err)
	}

	s.connMux.Lock()
	select {
	case <-s.stopChan:
		s.connMux.Unlock()
		conn.Close()
		return errors.New("websocket sink stopped")
	default:
	}
	s.conn = conn
	s.connMux.Unlock()

	// Nothing is expected from the other end, but its pings must be answered
	// and its close seen: both happen while reading.
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			if _, _, err := conn.NextReader(); err != nil {
				s.drop(conn)
				return
			}
		}
	}()

	return nil
}

// manageConnection monitors and reconnects the WebSocket
func (s *Sink) manageConnection() {
	defer s.wg.Done()

	ticker := time.NewTicker(s.ReconnectInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			if !s.Connected() {
				s.logger.Debug("Attempting to reconnect WebSocket")
				if err := s.connect(); err != nil {
					s.logger.Warn("Failed to reconnect", "error", err.Error())
				} else {
					s.logger.Info("WebSocket reconnected")
				}
			}

		case <-s.stopChan:
			return
		}
	}
}
