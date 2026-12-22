// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package command

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
)

func shell(script string) *Runner {
	return &Runner{Argv: []string{"/bin/sh", "-c", script}, Env: os.Environ(), StopGrace: 2 * time.Second}
}

func TestRunReturnsTheExitCode(t *testing.T) {
	for script, expected := range map[string]int{"exit 0": 0, "exit 42": 42, "kill -KILL $$": 128 + 9} {
		code, err := shell(script).Run(context.Background())
		if err != nil || code != expected {
			t.Errorf("%q: expected %d, got %d, %v", script, expected, code, err)
		}
	}
}

func TestRunReportsACommandThatCannotStart(t *testing.T) {
	runner := &Runner{Argv: []string{"no-such-command-anywhere"}, Env: os.Environ()}
	code, err := runner.Run(context.Background())
	if err == nil || code != core.ExitStart {
		t.Errorf("Expected exit code %d and an error, got %d, %v", core.ExitStart, code, err)
	}
}

func TestRunStopsAtTheTimeout(t *testing.T) {
	runner := shell("sleep 60")
	runner.Timeout = 300 * time.Millisecond
	begin := time.Now()
	code, err := runner.Run(context.Background())
	if err != nil || code != core.ExitTimeout {
		t.Errorf("Expected exit code %d, got %d, %v", core.ExitTimeout, code, err)
	}
	if time.Since(begin) > 10*time.Second {
		t.Error("The timeout did not stop the command")
	}
}

func TestRunStopsWhenTheContextEnds(t *testing.T) {
	marker := t.TempDir() + "/marker"
	// the command cleans up on TERM, then exits with a code of its own
	runner := shell(`trap 'echo stopped > "` + marker + `"; exit 7' TERM; sleep 60 & wait`)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(300 * time.Millisecond)
		cancel()
	}()
	code, err := runner.Run(ctx)
	if err != nil || code != 7 {
		t.Errorf("Expected the command's own exit code 7, got %d, %v", code, err)
	}
	if content, _ := os.ReadFile(marker); string(content) != "stopped\n" {
		t.Errorf("The command was not asked to stop: %q", content)
	}
}
