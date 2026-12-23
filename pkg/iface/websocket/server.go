// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package websocket implements the websocket interface on the event path: a
// WebSocket server on /ws whose clients send messages. At a fixed interval
// the workload is given what a client sent, either its latest message or, in
// the stream mode, the latest window of the bytes it sent, and the answer of
// the workload goes back to that client as one message.
//
// Each client has its own window: what two clients send is never mixed.
package websocket

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
	"go.opentelemetry.io/otel/metric"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/media"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
)

// Kind is the kind of the interface.
const Kind = "websocket"

// Path is where the interface accepts WebSocket connections.
const Path = "/ws"

// DefaultMaxMessageSize is the largest message a client may send: what fits
// one event.
const DefaultMaxMessageSize = 63 << 20

// writeTimeout bounds the sending of an answer to a client that stopped
// reading.
const writeTimeout = 10 * time.Second

// A client is pinged at an interval and has a while to show that it is there,
// with a pong or with a message.
const (
	DefaultPingInterval = 30 * time.Second
	DefaultPongTimeout  = 10 * time.Second
)

// Options configure the interface.
type Options struct {
	Configuration *Configuration
	Pipeline      pipeline.Pipeline
	// MaxClients bounds the clients connected at the same time when the
	// configuration does not. Default 1.
	MaxClients int
	// MaxMessageSize bounds a message. Default DefaultMaxMessageSize.
	MaxMessageSize int64
	// PingInterval is how often each client is pinged, and PongTimeout how
	// long after a ping it may stay silent before its connection is closed
	// and its place given up. A client that vanished without closing, as
	// happens behind an ingress, would otherwise keep its place for good.
	// Defaults: DefaultPingInterval and DefaultPongTimeout.
	PingInterval time.Duration
	PongTimeout  time.Duration
	Logger       *slog.Logger
	// MeterProvider defaults to the global one.
	MeterProvider metric.MeterProvider
}

// Server is a running websocket interface.
type Server struct {
	opts       Options
	maxClients int
	server     *http.Server
	listener   net.Listener
	upgrader   websocket.Upgrader

	// ctx ends when the interface shuts down
	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	clients  map[*client]struct{}
	reserved int // clients connected or being accepted
	closing  bool
	handlers sync.WaitGroup
	lastID   atomic.Uint64
}

// accumulator is what holds the input of a client between two intervals.
type accumulator interface {
	Push(data []byte)
	Snapshot() []byte
}

// client is one connection.
type client struct {
	id     string
	conn   *websocket.Conn
	input  accumulator
	buffer *media.Buffer
	// writeMu lets one message out at a time: a connection takes one writer
	writeMu sync.Mutex
	// gone is closed when the connection is over
	gone chan struct{}
	once sync.Once
}

// New returns an interface that is not listening yet.
func New(opts Options) (*Server, error) {
	if opts.Configuration == nil || opts.Pipeline == nil {
		return nil, errors.New("websocket interface: a configuration and a pipeline are required")
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.MaxMessageSize <= 0 {
		opts.MaxMessageSize = DefaultMaxMessageSize
	}
	if opts.PingInterval <= 0 {
		opts.PingInterval = DefaultPingInterval
	}
	if opts.PongTimeout <= 0 {
		opts.PongTimeout = DefaultPongTimeout
	}
	configuration := opts.Configuration
	opts.Logger = opts.Logger.With("interface", Kind, "name", configuration.Name)
	maxClients := configuration.MaxClients
	if maxClients == 0 {
		maxClients = max(opts.MaxClients, 1)
	}
	s := &Server{
		opts: opts, maxClients: maxClients, clients: map[*client]struct{}{},
		// any origin, as it has always been: the interface is an API, not a page
		upgrader: websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }},
	}
	mux := http.NewServeMux()
	mux.HandleFunc(Path, s.handleWS)
	s.server = &http.Server{Handler: mux, ReadHeaderTimeout: 30 * time.Second}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	return s, nil
}

// Start opens the port and serves in the background.
func (s *Server) Start() error {
	listener, err := net.Listen("tcp", s.opts.Configuration.WebSocketAddr)
	if err != nil {
		return fmt.Errorf("websocket interface %q: %w", s.opts.Configuration.Name, err)
	}
	s.listener = listener
	go func() {
		if err := s.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.opts.Logger.Error("websocket interface stopped", "error", err.Error())
		}
	}()
	return nil
}

// Addr is the address the interface listens on, once started.
func (s *Server) Addr() string {
	if s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

// Clients is the number of clients connected now.
func (s *Server) Clients() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.clients)
}

// Shutdown stops accepting clients, lets what is with the workload finish and
// its answer reach its client until ctx is done, then closes the connections.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.closing = true
	clients := make([]*client, 0, len(s.clients))
	for connected := range s.clients {
		clients = append(clients, connected)
	}
	s.mu.Unlock()
	s.cancel()

	// connections that became WebSockets are not the HTTP server's any more:
	// this only closes the port and the requests still being upgraded
	err := s.server.Shutdown(ctx)
	if err != nil {
		s.server.Close() // nolint: errcheck
	}
	var wg sync.WaitGroup
	for _, connected := range clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			stopped := make(chan struct{})
			go func() {
				connected.buffer.Stop(ctx)
				close(stopped)
			}()
			select {
			case <-stopped:
			case <-ctx.Done():
				// an answer on its way to a client that does not read must
				// not hold the shutdown: the connection is cut under it
				connected.conn.Close()
				<-stopped
			}
			connected.close(websocket.CloseGoingAway, "the server is shutting down")
		}()
	}
	wg.Wait()
	s.handlers.Wait()
	return err
}

// reserve takes a place for a client, or reports that there is none.
func (s *Server) reserve() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.reserved >= s.maxClients {
		return false
	}
	s.reserved++
	s.handlers.Add(1)
	return true
}

func (s *Server) release(connected *client) {
	s.mu.Lock()
	if connected != nil {
		delete(s.clients, connected)
	}
	s.reserved--
	s.mu.Unlock()
	s.handlers.Done()
}

// handleWS upgrades the request to a WebSocket and reads what the client
// sends until the connection is over.
func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	if !s.reserve() {
		s.opts.Logger.Warn("rejecting a WebSocket client: too many clients", "max", s.maxClients, "remote", r.RemoteAddr)
		http.Error(w, "too many websocket connections", http.StatusServiceUnavailable)
		return
	}
	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		// Upgrade answered the request
		s.release(nil)
		s.opts.Logger.Debug("WebSocket upgrade failed", "error", err.Error(), "remote", r.RemoteAddr)
		return
	}
	connected, err := s.newClient(conn)
	if err != nil {
		s.release(nil)
		conn.Close()
		s.opts.Logger.Error("a WebSocket client could not be served", "error", err.Error())
		return
	}
	// its buffer runs before the shutdown can see the client and stop it
	connected.buffer.Start()
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		connected.close(websocket.CloseGoingAway, "the server is shutting down")
		connected.buffer.Stop(context.Background())
		s.release(nil)
		return
	}
	s.clients[connected] = struct{}{}
	count := len(s.clients)
	s.mu.Unlock()
	s.opts.Logger.Info("WebSocket client connected", "connection", connected.id, "remote", r.RemoteAddr, "clients", count)

	go s.dispatch(connected)
	go s.keepAlive(connected)

	// Reading has a deadline that every sign of life moves on: a pong, which
	// answers the pings of keepAlive, or a message. A client that shows none
	// is gone, whatever the state of its connection.
	alive := func() {
		conn.SetReadDeadline(time.Now().Add(s.opts.PingInterval + s.opts.PongTimeout)) // nolint: errcheck
	}
	conn.SetPongHandler(func(string) error {
		alive()
		return nil
	})
	alive()
	conn.SetReadLimit(s.opts.MaxMessageSize)
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			var timeout net.Error
			switch {
			case errors.As(err, &timeout) && timeout.Timeout():
				s.opts.Logger.Info("WebSocket client is gone: it answered no ping", "connection", connected.id)
			case !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseNoStatusReceived) && s.ctx.Err() == nil:
				s.opts.Logger.Debug("WebSocket read ended", "connection", connected.id, "error", err.Error())
			}
			break
		}
		alive()
		connected.input.Push(data)
	}

	connected.close(websocket.CloseNormalClosure, "")
	// nobody is left to read an answer: what is with the workload is cancelled
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	connected.buffer.Stop(gone)
	s.release(connected)
	s.opts.Logger.Info("WebSocket client disconnected", "connection", connected.id, "clients", s.Clients())
}

func (s *Server) newClient(conn *websocket.Conn) (*client, error) {
	configuration := s.opts.Configuration
	connected := &client{id: strconv.FormatUint(s.lastID.Add(1), 10), conn: conn, gone: make(chan struct{})}
	if configuration.IsStream {
		window, err := media.NewWindow(configuration.ChunkBytes, configuration.MaxBytes, configuration.TrimBytes)
		if err != nil {
			return nil, err
		}
		connected.input = window
	} else {
		connected.input = &latestMessage{}
	}
	buffer, err := media.NewBuffer(media.Options{
		Interface: Kind, Name: configuration.Name, Operation: "message",
		// one at a time for each client: its answers come in the order of
		// what it sent
		Pipeline: s.opts.Pipeline, Lanes: 1, Deliver: connected.reply,
		Logger: s.opts.Logger.With("connection", connected.id), MeterProvider: s.opts.MeterProvider,
	})
	if err != nil {
		return nil, err
	}
	connected.buffer = buffer
	return connected, nil
}

// keepAlive pings the client at an interval, until its connection is over.
func (s *Server) keepAlive(connected *client) {
	ticker := time.NewTicker(s.opts.PingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-connected.gone:
			return
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		}
		// a control frame goes out between the frames of an answer
		if err := connected.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeTimeout)); err != nil {
			// the reader of the connection sees it closed and cleans up
			connected.conn.Close()
			return
		}
	}
}

// dispatch gives the workload, at every interval, what the client sent.
func (s *Server) dispatch(connected *client) {
	configuration := s.opts.Configuration
	ticker := time.NewTicker(time.Duration(configuration.ProcessingInterval) * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-connected.gone:
			return
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		}
		body := connected.input.Snapshot()
		if body == nil {
			continue
		}
		connected.buffer.Offer(&core.Event{
			ID: core.NewEventID(), Interface: Kind, Name: configuration.Name,
			Method: "websocket", ContentType: "application/octet-stream",
			Fields: map[string]any{"connection": connected.id},
			Body:   body, Timestamp: time.Now(),
		})
	}
}

// reply sends the answer of the workload to the client: as text when it is
// text, as a binary message otherwise.
func (c *client) reply(_ context.Context, _ *core.Event, response *core.Response) {
	messageType := websocket.TextMessage
	if !utf8.Valid(response.Body) {
		messageType = websocket.BinaryMessage
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.conn.SetWriteDeadline(time.Now().Add(writeTimeout)) // nolint: errcheck
	if err := c.conn.WriteMessage(messageType, response.Body); err != nil {
		// the reader of the connection sees it closed and cleans up
		c.conn.Close()
	}
}

// close ends the connection, telling the client why.
func (c *client) close(code int, reason string) {
	c.once.Do(func() {
		close(c.gone)
		c.writeMu.Lock()
		c.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(time.Second)) // nolint: errcheck
		c.writeMu.Unlock()
		c.conn.Close()
	})
}
