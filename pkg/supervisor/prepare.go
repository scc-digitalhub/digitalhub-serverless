// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package supervisor

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"
)

// PrepareEnvVar names the file in which the prepare step writes the
// environment it wants the workload to have, one NAME=value per line.
const PrepareEnvVar = "DH_PREPARE_ENV"

// RunPrepare runs the prepare step to completion and returns env extended
// with what the step wrote to the file named by DH_PREPARE_ENV. A timeout of
// zero means none. The step is stopped when ctx is cancelled.
func RunPrepare(ctx context.Context, argv, env []string, dir string, timeout time.Duration) ([]string, error) {
	envFile, err := os.CreateTemp("", "dh-prepare-env-")
	if err != nil {
		return nil, err
	}
	envFile.Close()
	defer os.Remove(envFile.Name())

	process, err := Start(Spec{Argv: argv, Env: SetEnv(env, PrepareEnvVar, envFile.Name()), Dir: dir})
	if err != nil {
		return nil, fmt.Errorf("starting the prepare step: %w", err)
	}
	var expired <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		expired = timer.C
	}
	select {
	case <-process.Done():
	case <-expired:
		process.Stop(5 * time.Second)
		return nil, fmt.Errorf("the prepare step did not finish within %s", timeout)
	case <-ctx.Done():
		process.Stop(5 * time.Second)
		return nil, ctx.Err()
	}
	if code, err := process.ExitCode(); err != nil || code != 0 {
		return nil, fmt.Errorf("the prepare step failed with exit status %d", code)
	}

	file, err := os.Open(envFile.Name())
	if err != nil {
		return nil, err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, found := strings.Cut(line, "=")
		if !found || name == "" {
			return nil, fmt.Errorf("the prepare step wrote an invalid line to %s: %q", PrepareEnvVar, line)
		}
		env = SetEnv(env, name, value)
	}
	return env, scanner.Err()
}

// ForwardSignal is the signal sent to a managed process when the gateway is
// asked to stop.
const ForwardSignal = syscall.SIGTERM
