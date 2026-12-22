// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package obs

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// HealthServer serves /startup, /ready and /live from the gates. Other
// handlers, such as /metrics, can be added to Mux before Start.
type HealthServer struct {
	Mux *http.ServeMux

	gates  *Gates
	server *http.Server
	// Address is where the server listens, once started.
	Address string
}

// NewHealthServer returns a server for the gates.
func NewHealthServer(gates *Gates) *HealthServer {
	h := &HealthServer{Mux: http.NewServeMux(), gates: gates}
	h.Mux.HandleFunc("GET /startup", h.answer(gates.Started))
	h.Mux.HandleFunc("GET /ready", h.answer(gates.Ready))
	h.Mux.HandleFunc("GET /live", h.answer(gates.Live))
	return h
}

func (h *HealthServer) answer(ok func() bool) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if ok() {
			w.WriteHeader(http.StatusOK)
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		json.NewEncoder(w).Encode(h.gates.Status()) // nolint: errcheck
	}
}

// Start listens on address and serves in the background.
func (h *HealthServer) Start(address string) error {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("health endpoint: %w", err)
	}
	h.Address = listener.Addr().String()
	h.server = &http.Server{Handler: h.Mux, ReadHeaderTimeout: 5 * time.Second}
	go h.server.Serve(listener) // nolint: errcheck
	return nil
}

// Stop closes the server.
func (h *HealthServer) Stop() {
	if h.server != nil {
		h.server.Close()
	}
}

// Check is the healthcheck command: it asks the health endpoint at address
// for path and returns nil when the answer is 200.
func Check(ctx context.Context, address, path string) error {
	if strings.HasPrefix(address, ":") {
		address = "127.0.0.1" + address
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+path, nil)
	if err != nil {
		return err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 64*1024))
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %d: %s", path, response.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}
