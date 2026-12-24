// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// These tests check what leaves the gateway in its traces when the content of
// calls is captured, and that nothing of it does otherwise.

// collector receives what a gateway exports over OTLP. The payloads are
// protocol buffers, in which names and string values are readable.
type collector struct {
	Endpoint string
	mu       sync.Mutex
	traces   []byte
}

func newCollector(t *testing.T) *collector {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := &collector{Endpoint: "http://" + listener.Addr().String()}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/v1/traces" {
			c.mu.Lock()
			c.traces = append(c.traces, body...)
			c.mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	})}
	go server.Serve(listener) // nolint: errcheck
	t.Cleanup(func() { server.Close() })
	return c
}

// exported stops the gateway, which flushes its spans, and returns the traces.
func (c *collector) exported(t *testing.T, g *gateway) []byte {
	t.Helper()
	g.cmd.Process.Signal(syscall.SIGTERM) // nolint: errcheck
	if code := g.exit(15 * time.Second); code != 0 {
		t.Errorf("Exit code %d after SIGTERM", code)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.traces
}

const (
	question = `{"question": "what the user asked, which is theirs"}`
	apiKey   = "Bearer sk-the-key-of-the-client"
)

// ask posts the question, with a credential, and returns the answer.
func ask(t *testing.T, g *gateway, path string) string {
	t.Helper()
	code, _, body := g.post(path, question, "Authorization", apiKey)
	if code != http.StatusOK {
		t.Fatalf("POST %s: %d %s", path, code, body)
	}
	return body
}

func TestTheContentOfCallsStaysOutOfTheTracesByDefault(t *testing.T) {
	traces := newCollector(t)
	g := start(t, serviceConfig, "OTEL_EXPORTER_OTLP_ENDPOINT="+traces.Endpoint)
	g.waitReady()
	ask(t, g, "/big")
	exported := traces.exported(t, g)
	if !bytes.Contains(exported, []byte("http.response.status_code")) {
		t.Fatalf("No span was exported (%d bytes)", len(exported))
	}
	for _, private := range []string{"what the user asked", "dh.request.body", "sk-the-key"} {
		if bytes.Contains(exported, []byte(private)) {
			t.Errorf("The traces have %q", private)
		}
	}
	if strings.Contains(g.log.String(), "OTEL_TRACING_CONTENT") {
		t.Error("The log speaks of content capture, which is off")
	}
}

func TestTheContentOfCallsIsInTheTracesWhenAsked(t *testing.T) {
	// a function: the event and its answer
	traces := newCollector(t)
	g := start(t, serviceConfig, "OTEL_EXPORTER_OTLP_ENDPOINT="+traces.Endpoint, "OTEL_TRACING_CONTENT=true", "OTEL_TRACING_CONTENT_MAX_BYTES=30")
	g.waitReady()
	ask(t, g, "/echo")
	if code, _, body := g.get("/stream"); code != 200 || !strings.HasPrefix(body, "part 0") {
		t.Fatalf("Stream: %d %q", code, body)
	}
	// it says so when it starts, in words that an operator cannot miss
	if log := g.log.String(); !strings.Contains(log, `"level":"WARN"`) || !strings.Contains(log, "recorded in the traces (OTEL_TRACING_CONTENT)") || !strings.Contains(log, `"max_bytes":30`) {
		t.Errorf("No warning at the start:\n%s", log)
	}
	exported := traces.exported(t, g)
	for _, expected := range []string{"dh.request.body", `{"question": "what the user as`, "dh.request.body.truncated", "dh.response.body", "part 0\npart 1\n"} {
		if !bytes.Contains(exported, []byte(expected)) {
			t.Errorf("Expected %q in the traces (%d bytes)", expected, len(exported))
		}
	}
	// cut where it was told to, and never a header
	for _, private := range []string{"which is theirs", "sk-the-key"} {
		if bytes.Contains(exported, []byte(private)) {
			t.Errorf("The traces have %q", private)
		}
	}

	// a server behind the openai interface: the prompt and the answer
	traces = newCollector(t)
	upstream := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	external(t, upstream)
	g = launch(t, fmt.Sprintf(`
version: 1
workload: {kind: server, http: "http://%s", readiness: {httpGet: /health, period: 50ms}}
interfaces: [{kind: openai, port: HTTP_PORT, provider: mock}]
health: {address: "127.0.0.1:HEALTH_PORT"}
`, upstream), "OTEL_EXPORTER_OTLP_ENDPOINT="+traces.Endpoint, "OTEL_TRACING_CONTENT=true")
	g.waitReady()
	code, _, answer := g.post("/v1/chat/completions", chatRequest, "Authorization", apiKey)
	if code != 200 {
		t.Fatalf("Chat: %d %s", code, answer)
	}
	exported = traces.exported(t, g)
	for _, expected := range []string{chatRequest, answer, "gen_ai.provider.name", "mock", "gen_ai.usage.output_tokens"} {
		if !bytes.Contains(exported, []byte(expected)) {
			t.Errorf("Expected %q in the traces (%d bytes)", expected, len(exported))
		}
	}
	if bytes.Contains(exported, []byte("sk-the-key")) {
		t.Error("The traces have the key of the client")
	}
}

func TestContentCaptureThatCannotBe(t *testing.T) {
	// asked for without anywhere to send traces: off, and the log says why
	g := start(t, serviceConfig, "OTEL_TRACING_CONTENT=true")
	g.waitReady()
	if log := g.log.String(); !strings.Contains(log, "no exporter of traces is configured") || strings.Contains(log, "recorded in the traces") {
		t.Errorf("Log:\n%s", log)
	}

	// a value that says neither yes nor no: off, and the function runs
	traces := newCollector(t)
	g = start(t, serviceConfig, "OTEL_EXPORTER_OTLP_ENDPOINT="+traces.Endpoint, "OTEL_TRACING_CONTENT=perhaps")
	g.waitReady()
	ask(t, g, "/big")
	if log := g.log.String(); !strings.Contains(log, "OTEL_TRACING_CONTENT must be true or false") {
		t.Errorf("Log:\n%s", log)
	}
	if exported := traces.exported(t, g); bytes.Contains(exported, []byte("what the user asked")) {
		t.Error("The traces have the content of a call")
	}

	// a size that cannot be read: the default
	traces = newCollector(t)
	g = start(t, serviceConfig, "OTEL_EXPORTER_OTLP_ENDPOINT="+traces.Endpoint, "OTEL_TRACING_CONTENT=1", "OTEL_TRACING_CONTENT_MAX_BYTES=plenty")
	g.waitReady()
	ask(t, g, "/big")
	if log := g.log.String(); !strings.Contains(log, "OTEL_TRACING_CONTENT_MAX_BYTES must be a size") || !strings.Contains(log, `"max_bytes":8192`) {
		t.Errorf("Log:\n%s", log)
	}
	if exported := traces.exported(t, g); !bytes.Contains(exported, []byte(question)) {
		t.Error("The traces do not have the content of the call")
	}
}
