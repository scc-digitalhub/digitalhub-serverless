// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package job

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
)

// script runs a shell script as the job and returns what it wrote to $OUT.
func script(t *testing.T, opts Options, body string) (int, string) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "out")
	opts.Argv = []string{"/bin/sh", "-c", body}
	opts.Env = append(os.Environ(), "OUT="+out)
	code := Run(context.Background(), opts)
	content, _ := os.ReadFile(out)
	return code, string(content)
}

func TestRunGivesTheExitCodeOfTheWorkload(t *testing.T) {
	if code, _ := script(t, Options{Name: "job"}, "exit 0"); code != 0 {
		t.Errorf("Expected 0, got %d", code)
	}
	if code, _ := script(t, Options{Name: "job"}, "exit 9"); code != 9 {
		t.Errorf("Expected 9, got %d", code)
	}
	if code := Run(context.Background(), Options{Name: "job", Argv: []string{"no-such-command-anywhere"}, Env: os.Environ()}); code != core.ExitStart {
		t.Errorf("Expected %d for a command that cannot start, got %d", core.ExitStart, code)
	}
}

func TestRunGivesTheInputAsAFile(t *testing.T) {
	code, out := script(t, Options{Name: "nightly", Input: []byte(`{"n": 1}`)},
		`cat "$DH_JOB_INPUT" > "$OUT"; echo "|$DH_INTERFACE_NAME" >> "$OUT"`)
	if code != 0 || out != "{\"n\": 1}|nightly\n" {
		t.Errorf("Unexpected result: %d %q", code, out)
	}

	// a file of the caller is passed as it is, and is not removed
	input := filepath.Join(t.TempDir(), "input.json")
	if err := os.WriteFile(input, []byte("from a file"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out = script(t, Options{Name: "job", InputFile: input}, `cat "$DH_JOB_INPUT" > "$OUT"; echo "|$DH_JOB_INPUT" >> "$OUT"`)
	if code != 0 || out != "from a file|"+input+"\n" {
		t.Errorf("Unexpected result: %d %q", code, out)
	}
	if _, err := os.Stat(input); err != nil {
		t.Errorf("The input file of the caller was removed: %v", err)
	}

	// without input the variable is not set
	if _, out := script(t, Options{Name: "job"}, `echo "[${DH_JOB_INPUT-unset}]" > "$OUT"`); out != "[unset]\n" {
		t.Errorf("Expected no input variable, got %q", out)
	}
}

func TestRunStopsAtTheTimeout(t *testing.T) {
	begin := time.Now()
	code, _ := script(t, Options{Name: "job", Timeout: 300 * time.Millisecond}, "sleep 60")
	if code != core.ExitTimeout {
		t.Errorf("Expected %d, got %d", core.ExitTimeout, code)
	}
	if time.Since(begin) > 10*time.Second {
		t.Error("The timeout did not stop the job")
	}
}

func TestRunGivesTheTraceToTheWorkload(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	defer otel.SetTracerProvider(previous)

	code, out := script(t, Options{Name: "job"}, `echo "$TRACEPARENT" > "$OUT"; exit 3`)
	spans := recorder.Ended()
	if code != 3 || len(spans) != 1 {
		t.Fatalf("Expected exit code 3 and one span, got %d and %d spans", code, len(spans))
	}
	span := spans[0]
	if span.Name() != "job" || !strings.Contains(out, span.SpanContext().TraceID().String()) || !strings.Contains(out, span.SpanContext().SpanID().String()) {
		t.Errorf("The workload did not get the span of the job: %q", out)
	}
	exitCode := ""
	for _, attribute := range span.Attributes() {
		if attribute.Key == "process.exit.code" {
			exitCode = attribute.Value.Emit()
		}
	}
	if exitCode != "3" {
		t.Errorf("Expected the exit code on the span, got %q", exitCode)
	}
}
