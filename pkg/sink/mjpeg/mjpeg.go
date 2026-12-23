// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package mjpeg is the sink that serves the answers of a function as an MJPEG
// stream over HTTP: every answer is one JPEG frame, sent to each client that
// is connected at that moment.
package mjpeg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"
)

// Kind is the kind of the sink.
const Kind = "mjpeg"

// Configuration for MJPEG sink
type Configuration struct {
	Port     int    `json:"port,omitempty"`
	Path     string `json:"path,omitempty"`
	Boundary string `json:"boundary,omitempty"`
}

// Sink implements MJPEG HTTP streaming
type Sink struct {
	logger        *slog.Logger
	configuration *Configuration
	server        *http.Server
	listener      net.Listener
	frameChan     chan []byte
	clients       map[chan []byte]struct{}
	clientsMux    sync.RWMutex
	stopChan      chan struct{}
	stopOnce      sync.Once
	wg            sync.WaitGroup
}

// New returns the sink that attributes describe. It is not started.
func New(attributes json.RawMessage, logger *slog.Logger) (*Sink, error) {
	config := &Configuration{
		Port:     8081,
		Path:     "/stream",
		Boundary: "frame",
	}
	if err := json.Unmarshal(attributes, config); err != nil {
		return nil, fmt.Errorf("failed to parse mjpeg sink configuration: %w", err)
	}
	return &Sink{
		logger:        logger,
		configuration: config,
		frameChan:     make(chan []byte, 10),
		clients:       make(map[chan []byte]struct{}),
		stopChan:      make(chan struct{}),
	}, nil
}

// Start opens the port and serves the stream in the background.
func (s *Sink) Start() error {
	mux := http.NewServeMux()
	mux.HandleFunc(s.configuration.Path, s.handleStream)
	s.server = &http.Server{Handler: mux, ReadHeaderTimeout: 30 * time.Second}

	// a port that is taken fails the start, not the first client
	listener, err := net.Listen("tcp", fmt.Sprintf(":%d", s.configuration.Port))
	if err != nil {
		return fmt.Errorf("mjpeg sink: %w", err)
	}
	s.listener = listener
	s.logger.Info("MJPEG sink listening", "address", listener.Addr().String(), "path", s.configuration.Path)

	// Start frame broadcaster
	s.wg.Add(1)
	go s.broadcastFrames()

	// Start HTTP server
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if err := s.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logger.Error("MJPEG server error", "error", err.Error())
		}
	}()

	return nil
}

// Addr is the address the sink listens on, once started.
func (s *Sink) Addr() string {
	if s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

// Stop ends the streams of the clients and closes the port.
func (s *Sink) Stop(ctx context.Context) error {
	s.stopOnce.Do(func() { close(s.stopChan) })
	if s.server == nil {
		return nil
	}
	// the streams end on stopChan; a client that does not read is cut off
	// when ctx is done
	err := s.server.Shutdown(ctx)
	if err != nil {
		s.server.Close() // nolint: errcheck
	}
	s.wg.Wait()
	return err
}

// Write sends a frame to the MJPEG stream
func (s *Sink) Write(ctx context.Context, data []byte, metadata map[string]any) error {
	select {
	case <-s.stopChan:
		return errors.New("mjpeg sink stopped")
	default:
	}
	select {
	case s.frameChan <- data:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-s.stopChan:
		return errors.New("mjpeg sink stopped")
	case <-time.After(100 * time.Millisecond):
		// Drop frame if channel is full
		s.logger.Debug("Dropping frame - channel full")
		return nil
	}
}

// Kind returns the sink type
func (s *Sink) Kind() string {
	return Kind
}

// handleStream handles HTTP requests for the MJPEG stream
func (s *Sink) handleStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		s.logger.Error("Response writer does not support flushing")
		http.Error(w, "Streaming not supported", http.StatusInternalServerError)
		return
	}
	s.logger.Debug("New MJPEG client connected", "remote", r.RemoteAddr)

	clientChan := make(chan []byte, 5)

	s.clientsMux.Lock()
	s.clients[clientChan] = struct{}{}
	s.clientsMux.Unlock()

	defer func() {
		s.clientsMux.Lock()
		delete(s.clients, clientChan)
		s.clientsMux.Unlock()
		s.logger.Debug("MJPEG client disconnected", "remote", r.RemoteAddr)
	}()

	w.Header().Set("Content-Type", fmt.Sprintf("multipart/x-mixed-replace; boundary=%s", s.configuration.Boundary))
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "close")
	// The headers go out now, so that a client knows it is connected before
	// the first frame; it is among the clients already, and gets every frame
	// written from here on.
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	for {
		select {
		case frame := <-clientChan:
			// Write boundary
			if _, err := fmt.Fprintf(w, "--%s\r\n", s.configuration.Boundary); err != nil {
				return
			}

			// Write headers
			if _, err := fmt.Fprintf(w, "Content-Type: image/jpeg\r\n"); err != nil {
				return
			}
			if _, err := fmt.Fprintf(w, "Content-Length: %d\r\n\r\n", len(frame)); err != nil {
				return
			}

			// Write frame data
			if _, err := w.Write(frame); err != nil {
				return
			}

			// Write trailing newline
			if _, err := w.Write([]byte("\r\n")); err != nil {
				return
			}

			flusher.Flush()

		case <-r.Context().Done():
			return

		case <-s.stopChan:
			return
		}
	}
}

// broadcastFrames broadcasts frames to all connected clients
func (s *Sink) broadcastFrames() {
	defer s.wg.Done()

	for {
		select {
		case frame := <-s.frameChan:
			s.clientsMux.RLock()
			for clientChan := range s.clients {
				select {
				case clientChan <- frame:
					// Frame sent successfully
				default:
					// Client channel full - drop frame for this client
					s.logger.Debug("Dropping frame for slow client")
				}
			}
			s.clientsMux.RUnlock()

		case <-s.stopChan:
			return
		}
	}
}
