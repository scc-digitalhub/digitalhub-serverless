// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"

	"go.opentelemetry.io/otel/metric"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/relay"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
)

// PassThroughConfiguration holds the attributes of a websocket interface in
// front of a server workload: a process that is a WebSocket server already.
// The gateway relays its connections, and builds no events: the attributes
// that shape events do not apply.
type PassThroughConfiguration struct {
	Name string `json:"name"`
	// WebSocketAddr is where to listen, for example ":9001".
	WebSocketAddr string `json:"websocket_addr"`
}

// NewPassThroughConfiguration returns the configuration of an interface in
// front of a server, which decode reads from the configuration file.
func NewPassThroughConfiguration(decode func(target any) error) (*PassThroughConfiguration, error) {
	var given map[string]json.RawMessage
	if err := decode(&given); err != nil {
		return nil, fmt.Errorf("invalid websocket interface: %w", err)
	}
	var misplaced []string
	for name := range given {
		switch name {
		case "kind", "name", "websocket_addr":
		case "max_clients":
			return nil, errors.New("invalid websocket interface: max_clients does not apply in front of a server workload: a connection is a call in flight for as long as it is open, and workload.maxInFlight bounds them")
		default:
			misplaced = append(misplaced, name)
		}
	}
	if len(misplaced) > 0 {
		sort.Strings(misplaced)
		return nil, fmt.Errorf("invalid websocket interface: %s shape the events of a function, and do not apply in front of a server workload: its connections are relayed as they are", strings.Join(misplaced, ", "))
	}
	configuration := PassThroughConfiguration{}
	if err := decode(&configuration); err != nil {
		return nil, fmt.Errorf("invalid websocket interface: %w", err)
	}
	if configuration.WebSocketAddr == "" {
		return nil, errors.New("invalid websocket interface: websocket_addr is required")
	}
	if configuration.Name == "" {
		configuration.Name = Kind
	}
	return &configuration, nil
}

// PassThroughOptions configure the interface in front of a server.
type PassThroughOptions struct {
	Configuration *PassThroughConfiguration
	Upstream      core.HTTPUpstream
	Pipeline      pipeline.Pipeline
	Logger        *slog.Logger
	// MeterProvider defaults to the global one.
	MeterProvider metric.MeterProvider
}

// PassThroughOperation names the span of a connection that asks to be
// upgraded to WebSocket.
const PassThroughOperation = "websocket"

// NewPassThrough returns the websocket interface in front of a server
// workload, not listening yet. A connection is relayed as the bytes it is
// made of, on any path: what the client and the server agree on in the
// handshake, a subprotocol or an extension that compresses, is theirs, and
// so are pings and the closing handshake. The gateway reads the heads of the
// frames as they pass, to count the messages and their bytes. A request that
// asks for no upgrade is relayed like any HTTP request, for the server to
// answer as it does. See docs/design/serverless-gateway.md, section 6.6.3.
func NewPassThrough(opts PassThroughOptions) (*relay.HTTP, error) {
	if opts.Configuration == nil || opts.Pipeline == nil {
		return nil, errors.New("websocket interface: a configuration and a pipeline are required")
	}
	configuration := opts.Configuration
	return relay.NewHTTP(relay.HTTPOptions{
		Kind: Kind, Name: configuration.Name, Address: configuration.WebSocketAddr,
		Upstream: opts.Upstream, Pipeline: opts.Pipeline, ObserveWebSocket: true,
		Describe: func(request *http.Request) relay.Exchange {
			if strings.EqualFold(request.Header.Get("Upgrade"), "websocket") {
				return relay.Exchange{Operation: PassThroughOperation}
			}
			return relay.Exchange{}
		},
		Logger: opts.Logger, MeterProvider: opts.MeterProvider,
	})
}
