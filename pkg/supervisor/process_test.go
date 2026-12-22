// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package supervisor

import (
	"context"
	"os"
	"testing"
	"time"
)

func wait(t *testing.T, p *Process) int {
	t.Helper()
	select {
	case <-p.Done():
	case <-time.After(20 * time.Second):
		t.Fatal("The process did not exit")
	}
	code, err := p.ExitCode()
	if err != nil {
		t.Fatalf("Unexpected wait error: %v", err)
	}
	return code
}

func TestExitCodes(t *testing.T) {
	for script, expected := range map[string]int{
		"exit 0":        0,
		"exit 7":        7,
		"kill -TERM $$": 128 + 15,
		"kill -KILL $$": 128 + 9,
	} {
		process, err := Start(Spec{Argv: []string{"/bin/sh", "-c", script}, Env: os.Environ()})
		if err != nil {
			t.Fatal(err)
		}
		if code := wait(t, process); code != expected {
			t.Errorf("%q: expected exit code %d, got %d", script, expected, code)
		}
	}
}

func TestStartFailsForMissingExecutable(t *testing.T) {
	if _, err := Start(Spec{Argv: []string{"no-such-executable-here"}, Env: os.Environ()}); err == nil {
		t.Fatal("Expected an error")
	}
}

func TestStopKillsAProcessThatIgnoresTerm(t *testing.T) {
	// the shell ignores TERM and starts a child that would outlive it
	process, err := Start(Spec{Argv: []string{"/bin/sh", "-c", "trap '' TERM; sleep 60 & wait"}, Env: os.Environ()})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	begin := time.Now()
	process.Stop(300 * time.Millisecond)
	if elapsed := time.Since(begin); elapsed > 5*time.Second {
		t.Errorf("Stop took %s", elapsed)
	}
	if code, _ := process.ExitCode(); code != 128+9 {
		t.Errorf("Expected the process to be killed, got exit code %d", code)
	}
}

func TestLookPathUsesThePathOfTheEnvironment(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/tool", []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	found, err := LookPath("tool", []string{"PATH=" + dir})
	if err != nil || found != dir+"/tool" {
		t.Errorf("Expected %s/tool, got %q, %v", dir, found, err)
	}
	if _, err := LookPath("tool", []string{"PATH=/nonexistent"}); err == nil {
		t.Error("Expected an error outside the PATH")
	}
}

func TestPrepareExportsItsEnvironment(t *testing.T) {
	env, err := RunPrepare(context.Background(),
		[]string{"/bin/sh", "-c", `echo "VIRTUAL_ENV=/tmp/venv" >> "$DH_PREPARE_ENV"; echo "PATH=/tmp/venv/bin:$PATH" >> "$DH_PREPARE_ENV"`},
		[]string{"PATH=/usr/bin:/bin", "KEEP=1"}, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if GetEnv(env, "VIRTUAL_ENV") != "/tmp/venv" || GetEnv(env, "PATH") != "/tmp/venv/bin:/usr/bin:/bin" || GetEnv(env, "KEEP") != "1" {
		t.Errorf("Unexpected environment: %v", env)
	}
}

func TestPrepareFailures(t *testing.T) {
	if _, err := RunPrepare(context.Background(), []string{"/bin/sh", "-c", "exit 3"}, os.Environ(), "", 0); err == nil {
		t.Error("Expected an error for a failing step")
	}
	begin := time.Now()
	if _, err := RunPrepare(context.Background(), []string{"/bin/sh", "-c", "sleep 60"}, os.Environ(), "", 200*time.Millisecond); err == nil {
		t.Error("Expected an error for a step over its timeout")
	}
	if time.Since(begin) > 10*time.Second {
		t.Error("The timeout did not stop the step")
	}
}

func TestBackoff(t *testing.T) {
	var backoff Backoff
	expected := []time.Duration{1, 2, 4, 8, 16, 30, 30}
	for index, seconds := range expected {
		if delay := backoff.Next(); delay != seconds*time.Second {
			t.Errorf("Restart %d: expected %ds, got %s", index, seconds, delay)
		}
	}
	backoff.Reset()
	if backoff.Next() != time.Second || backoff.Failures() != 1 {
		t.Error("Reset did not start over")
	}
}
