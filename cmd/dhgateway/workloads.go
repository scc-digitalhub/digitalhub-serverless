// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/config"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/obs"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/supervisor"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/workload/server"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/workload/tvm"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/workload/worker"
)

// A workload is started in one of three ways: a model loaded into the
// gateway, a server that is started or connected to, and workers of the
// worker protocol. The three stay three: what their gates mean and the exit
// codes of the gateway differ, for the reasons section 6.6 of the design
// gives. They say where they are in one way, through a reporter.

// reporter is how a workload says where it is, whatever way it was started:
// the state of its gates, that it exited and is not started again, and that
// it does not come back.
type reporter struct {
	ctx     context.Context
	gates   *obs.Gates
	metrics *obs.WorkloadMetrics
	fatal   chan<- int
}

// gate sets a gate of the workload. Once the gateway is stopping nothing is
// reported: a workload that leaves then is not a failure.
func (r reporter) gate(name string, state obs.GateState, detail string) {
	if r.ctx.Err() != nil {
		return
	}
	r.gates.Set(name, state, detail)
}

// started reports whether the workload has been started once.
func (r reporter) started() bool { return r.gates.Started() }

// exited says that the workload exited and is not started again: the
// gateway ends with this exit code.
func (r reporter) exited(exitCode int) {
	select {
	case r.fatal <- exitCode:
	default:
	}
}

// lost says that the workload does not come back: the gateway is not live.
func (r reporter) lost(why string) { r.gates.Kill(why) }

// checkWorkload is what the schema cannot say of a workload.
func checkWorkload(cfg *config.Config) error {
	workload := cfg.Workload
	switch workload.Kind {
	case config.KindTVM:
		if !tvm.Available {
			return errors.New("workload kind tvm needs a gateway built with the tvm tag: this one was built without it")
		}
	case config.KindServer:
		if err := server.CheckAddresses(workload.HTTP, workload.GRPC, workload.AllowRemote); err != nil {
			return fmt.Errorf("invalid configuration:\n  at /workload: %v", err)
		}
		// the readiness checks must fit what the server serves
		checked, err := server.New(serverOptions(cfg, nil))
		if err != nil {
			return fmt.Errorf("invalid configuration:\n  at /workload: %v", err)
		}
		checked.Close(context.Background()) // nolint: errcheck
	case config.KindPython:
		return checkAbandon(workload)
	case config.KindWorker:
		if workload.Address == "" {
			return checkAbandon(workload)
		}
		if workload.AbandonTimeout.Or(0) > 0 {
			return errors.New("invalid configuration:\n  at /workload/abandonTimeout: it replaces the process of a worker that still handles a call given up; a worker at workload.address is not the gateway's to replace")
		}
		// an external worker: one connection, to an address of the pod
		if err := worker.CheckAddress(workload.Address, workload.AllowRemote); err != nil {
			return fmt.Errorf("invalid configuration:\n  at /workload: %v", err)
		}
		if workload.Workers > 1 {
			return errors.New("invalid configuration:\n  at /workload/workers: it is the number of processes the gateway starts from workload.command; a worker at workload.address is reached on one connection, and says itself how many events it takes at a time")
		}
		if workload.Restart != "" {
			return errors.New("invalid configuration:\n  at /workload/restart: it says what happens when a process the gateway started exits; a worker at workload.address is not the gateway's to restart: the gateway connects to it again for as long as it takes")
		}
	}
	return nil
}

// checkAbandon is the check of abandonTimeout for workers the gateway starts:
// one that is ended to be replaced must be one that is started again.
func checkAbandon(workload config.Workload) error {
	if workload.AbandonTimeout.Or(0) > 0 && workload.Restart == "never" {
		return errors.New("invalid configuration:\n  at /workload/abandonTimeout: it replaces the process of a worker that still handles a call given up, and with restart: never no process is replaced")
	}
	return nil
}

// startTVM loads the model into the gateway. It returns the workload, or nil
// and the exit code of the gateway.
func startTVM(cfg *config.Config, report reporter, logger *slog.Logger) (core.Workload, int) {
	report.gate(obs.GateStarted, obs.GatePassed, "the model runs inside the gateway")
	report.gate(obs.GateInitialized, obs.GatePending, "loading the model")
	model, err := tvm.New(tvm.Options{
		ModelDir: cfg.Workload.ModelDir, NumThreads: cfg.Workload.NumThreads, Workers: cfg.Workload.Workers, Logger: logger,
	})
	if err != nil {
		logger.Error("the model could not be loaded", "error", err.Error())
		return nil, core.ExitInitFailed
	}
	report.gate(obs.GateInitialized, obs.GatePassed, "")
	return model, 0
}

// serverOptions are the options of a server workload, as the configuration
// gives them.
func serverOptions(cfg *config.Config, env []string) server.Options {
	workload := cfg.Workload
	options := server.Options{
		HTTP: workload.HTTP, GRPC: workload.GRPC,
		Command: workload.Command, Env: env,
		// a server is the whole workload: when it exits the gateway does
		// too, unless the configuration asks to start it again in place
		Restart:     workload.Restart == "always",
		InitTimeout: workload.InitTimeout.Or(0),
		// what "ready" means when the configuration does not say: the
		// interfaces the server is behind tell
		Protocol: readinessOf(cfg),
	}
	if readiness := workload.Readiness; readiness != nil {
		options.Readiness = server.Readiness{
			HTTPGet: readiness.HTTPGet, GRPC: readiness.GRPC, TCP: readiness.TCP, Models: readiness.Models,
			Period: readiness.Period.Or(0), Timeout: readiness.Timeout.Or(0), FailureThreshold: readiness.FailureThreshold,
		}
		if warmup := readiness.Warmup; warmup != nil {
			options.Readiness.Warmup = &server.Warmup{
				Path: warmup.Path, Method: warmup.Method, ContentType: warmup.ContentType, Timeout: warmup.Timeout.Or(0),
			}
			// a string is the body as it is; any other value is its JSON form
			switch body := warmup.Body.(type) {
			case nil:
			case string:
				options.Readiness.Warmup.Body = []byte(body)
			default:
				options.Readiness.Warmup.Body, _ = json.Marshal(body)
			}
		}
	}
	return options
}

// startServer starts a managed server, or connects to an external one, and
// waits until it is ready. It returns the workload, or nil and the exit code
// of the gateway.
func startServer(ctx context.Context, cfg *config.Config, env []string, report reporter, logger *slog.Logger) (*server.Server, int) {
	names := map[server.Gate]string{
		server.GateStarted: obs.GateStarted, server.GateInitialized: obs.GateInitialized, server.GateWarm: obs.GateWarm,
	}
	options := serverOptions(cfg, env)
	options.Logger = logger
	options.OnGate = func(gate server.Gate, state server.State, detail string) {
		report.gate(names[gate], obs.GateState(state), detail)
	}
	options.OnExit = report.exited
	options.OnRestart = report.metrics.Restarted
	options.OnRestartsExhausted = func() { report.lost("the server does not come back") }
	workload, err := server.New(options)
	if err != nil {
		logger.Error("the workload could not be started", "error", err.Error())
		return nil, core.ExitConfig
	}
	if err := workload.Start(ctx); err != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		workload.Close(closeCtx) // nolint: errcheck
		var exited *server.ExitError
		var notReady *server.NotReadyError
		switch {
		case errors.As(err, &exited):
			// the exit of the server is the exit of the gateway, so that
			// the pod shows why
			logger.Error("the server exited before it was ready", "exit_code", exited.Code)
			if exited.Code == 0 {
				return nil, 1
			}
			return nil, exited.Code
		case errors.As(err, &notReady):
			logger.Error("the server was not ready in time", "after", notReady.After.String(), "detail", notReady.Detail)
			return nil, core.ExitStart
		case ctx.Err() != nil:
			return nil, 0 // asked to stop while starting
		default:
			logger.Error("the workload could not be started", "error", err.Error())
			return nil, core.ExitStart
		}
	}
	return workload, 0
}

// startWorkers starts the workers of the worker protocol and waits until
// they are ready: the processes of a Python function, those of the command
// of a worker, or the connection to a worker that someone else runs. It
// returns the pool, or nil and the exit code of the gateway.
func startWorkers(ctx context.Context, cfg *config.Config, env []string, report reporter, logger *slog.Logger) (*worker.Pool, int) {
	workload := cfg.Workload
	// the workers log at the level of the gateway
	env = supervisor.SetEnv(env, "DH_LOG_LEVEL", cfg.Log.Level)
	var command func(workerID int) []string
	var preload func(socket string) []string
	external := false
	switch {
	case workload.Kind == config.KindPython:
		env = supervisor.SetEnv(worker.PythonEnv(env), "DH_LOG_LEVEL", cfg.Log.Level)
		command = worker.PythonWorkerCommand(env, workload.Handler, workload.Concurrency)
		if workload.Preload {
			// the function is loaded once, and the workers are forked from
			// the process that holds it
			preload = worker.PythonPreloadCommand(env, workload.Handler, workload.Concurrency)
		}
	case workload.Address != "":
		external = true
	default:
		// the same command for every worker: which one it is, it is told
		// in the first frame
		command = func(int) []string { return workload.Command }
	}
	// How long a worker may take nothing before it is taken for frozen. A
	// worker whose code blocks where it should read looks the same for as
	// long as that code runs, so the time is the configuration's to set,
	// and zero there means never.
	stall := workload.StallTimeout.Or(worker.DefaultStallTimeout)
	if stall == 0 {
		stall = worker.NoStallTimeout
	}
	pool := worker.NewPool(worker.Options{
		Command:      command,
		Preload:      preload,
		Address:      workload.Address,
		Env:          env,
		Workers:      workload.Workers,
		StallTimeout: stall,
		// zero, the default, leaves a call that was given up its place
		// for as long as the function runs
		AbandonTimeout: workload.AbandonTimeout.Or(0),
		InitTimeout:    workload.InitTimeout.Or(0),
		Restart:        workload.Restart != "never",
		Logger:         logger,
		OnStarted: func() {
			if !external {
				// for an external worker the gate is the connection,
				// which the state below reports with its address
				report.gate(obs.GateStarted, obs.GatePassed, "")
			}
		},
		OnState: func(state worker.State) {
			if external {
				// what is started is the connection: the worker is not
				// the gateway's to start
				switch {
				case state.Connected > 0:
					report.gate(obs.GateStarted, obs.GatePassed, "connected to "+workload.Address)
				case report.started():
					report.gate(obs.GateStarted, obs.GateFailed, state.Detail)
				default:
					report.gate(obs.GateStarted, obs.GatePending, state.Detail)
				}
			}
			switch {
			case state.Ready == state.Total:
				report.gate(obs.GateInitialized, obs.GatePassed, "")
			case !report.started():
				report.gate(obs.GateInitialized, obs.GatePending, state.Detail)
			case state.Ready > 0:
				// after the start the gateway stays ready with fewer workers
				report.gate(obs.GateInitialized, obs.GatePassed, fmt.Sprintf("%d of %d workers ready; %s", state.Ready, state.Total, state.Detail))
			default:
				report.gate(obs.GateInitialized, obs.GateFailed, "no worker is ready; "+state.Detail)
			}
		},
		OnExit:      func(_, exitCode int) { report.exited(exitCode) },
		OnRestart:   report.metrics.Restarted,
		OnAbandoned: report.metrics.Abandoned,
		OnRestartsExhausted: func(workerID int) {
			report.lost(fmt.Sprintf("worker %d does not come back", workerID))
		},
	})
	if err := pool.Start(ctx); err != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		pool.Close(closeCtx) // nolint: errcheck
		var initErr *worker.InitError
		var notReady *worker.NotReadyError
		switch {
		case errors.As(err, &initErr):
			logger.Error("the function could not be initialised", "worker_id", initErr.WorkerID, "error", initErr.Message, "traceback", initErr.Traceback)
			return nil, core.ExitInitFailed
		case errors.As(err, &notReady):
			logger.Error("the worker was not ready in time", "address", workload.Address, "after", notReady.After.String(), "detail", notReady.Detail)
			return nil, core.ExitStart
		case ctx.Err() != nil:
			return nil, 0 // asked to stop while starting
		default:
			logger.Error("the workload could not be started", "error", err.Error())
			return nil, core.ExitStart
		}
	}
	return pool, 0
}
