// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package command runs a workload to completion: a job.
package command

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/supervisor"
)

// Runner is a process that is started, waited for, and whose exit code is the
// result.
type Runner struct {
	Argv []string
	Env  []string
	Dir  string
	// Timeout stops the process and gives core.ExitTimeout; zero means none.
	Timeout time.Duration
	// StopGrace is the time the process has to exit after it was asked to
	// stop, before it is killed. Default 30 s.
	StopGrace time.Duration
	Logger    *slog.Logger
}

var _ core.Runner = (*Runner)(nil)

// Run implements core.Runner. When ctx is cancelled the process is asked to
// stop and its own exit code is returned.
func (r *Runner) Run(ctx context.Context) (int, error) {
	grace := r.StopGrace
	if grace == 0 {
		grace = 30 * time.Second
	}
	process, err := supervisor.Start(supervisor.Spec{Argv: r.Argv, Env: r.Env, Dir: r.Dir})
	if err != nil {
		return core.ExitStart, fmt.Errorf("starting the workload: %w", err)
	}
	if r.Logger != nil {
		r.Logger.Debug("job started", "pid", process.Pid())
	}
	var expired <-chan time.Time
	if r.Timeout > 0 {
		timer := time.NewTimer(r.Timeout)
		defer timer.Stop()
		expired = timer.C
	}
	select {
	case <-process.Done():
	case <-expired:
		process.Stop(min(grace, 5*time.Second))
		return core.ExitTimeout, nil
	case <-ctx.Done():
		process.Stop(grace)
	}
	code, err := process.ExitCode()
	if err != nil {
		return 1, err
	}
	return code, nil
}
