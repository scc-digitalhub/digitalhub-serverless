// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Command dhgateway is the DigitalHub serverless gateway: it puts a set of
// interfaces in front of one workload and adds the common functions.
// See docs/design/serverless-gateway.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"strconv"
	"syscall"
	"time"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/config"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	httpiface "github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/http"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/job"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/obs"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/supervisor"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/workload/worker"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `dhgateway puts interfaces in front of one workload.

Usage:
  dhgateway run [--config <file>]       run the gateway
  dhgateway validate --config <file>    check a configuration file
  dhgateway healthcheck [--address <host:port>] [--path /ready]
                                        ask the health endpoint; exit 0 or 1
  dhgateway version                     print the version

The configuration file is given by --config, else by DH_CONFIG, else it is
` + config.DefaultPath + `.
`

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return core.ExitConfig
	}
	switch args[0] {
	case "run":
		flags := flag.NewFlagSet("run", flag.ContinueOnError)
		path := flags.String("config", "", "configuration file")
		if err := flags.Parse(args[1:]); err != nil {
			return core.ExitConfig
		}
		return runGateway(*path)
	case "validate":
		flags := flag.NewFlagSet("validate", flag.ContinueOnError)
		path := flags.String("config", "", "configuration file")
		if err := flags.Parse(args[1:]); err != nil {
			return core.ExitConfig
		}
		cfg, err := config.Load(*path)
		if err == nil {
			err = supported(cfg)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return core.ExitConfig
		}
		fmt.Println("the configuration is valid")
		return 0
	case "healthcheck":
		flags := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
		address := flags.String("address", "", "address of the health endpoint; default DH_HEALTH_ADDR, else "+config.DefaultHealthAddress)
		path := flags.String("path", "/ready", "endpoint to ask: /ready, /startup or /live")
		if err := flags.Parse(args[1:]); err != nil {
			return core.ExitConfig
		}
		if *address == "" {
			*address = os.Getenv("DH_HEALTH_ADDR")
		}
		if *address == "" {
			*address = config.DefaultHealthAddress
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := obs.Check(ctx, *address, *path); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	case "version":
		fmt.Printf("dhgateway %s %s %s/%s\n", version, runtime.Version(), runtime.GOOS, runtime.GOARCH)
		if info, ok := debug.ReadBuildInfo(); ok {
			for _, setting := range info.Settings {
				if setting.Key == "-tags" && setting.Value != "" {
					fmt.Println("build tags:", setting.Value)
				}
			}
		}
		return 0
	case "help", "-h", "--help":
		fmt.Print(usage)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", args[0], usage)
		return core.ExitConfig
	}
}

// supported rejects what the schema accepts but this version does not
// implement yet, with the phase of the plan that brings it.
func supported(cfg *config.Config) error {
	workload := cfg.Workload
	switch workload.Kind {
	case config.KindPython:
		if workload.Preload {
			return errors.New("workload.preload is not implemented yet (phase 7 of the plan)")
		}
	case config.KindCommand:
	case config.KindTVM:
		return errors.New("workload kind tvm is not implemented yet (phase 2 of the plan)")
	case config.KindServer:
		return errors.New("workload kind server is not implemented yet (phase 5 of the plan)")
	case config.KindWorker:
		return errors.New("workload kind worker is not implemented yet (phase 6 of the plan)")
	}
	phases := map[string]int{
		config.InterfaceOpenInference: 2, config.InterfaceExtProc: 2,
		config.InterfaceWebSocket: 3, config.InterfaceRTSP: 3, config.InterfaceMJPEG: 3,
		config.InterfaceOpenAI: 5,
	}
	for _, iface := range cfg.Interfaces {
		if phase, later := phases[iface.Kind]; later {
			return fmt.Errorf("interface kind %s is not implemented yet (phase %d of the plan)", iface.Kind, phase)
		}
	}
	return nil
}

func runGateway(path string) int {
	cfg, err := config.Load(path)
	if err == nil {
		err = supported(cfg)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return core.ExitConfig
	}
	logger := obs.NewLogger(os.Stdout, cfg.Log.Level)
	slog.SetDefault(logger)
	if err := supervisor.BecomeSubreaper(); err != nil {
		logger.Debug("the gateway is not a child subreaper", "error", err.Error())
	}

	// SIGTERM and SIGINT start the shutdown
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	gates := obs.NewGates(logger)
	health := obs.NewHealthServer(gates)
	telemetry, err := obs.SetupTelemetry(ctx, obs.TelemetryOptions{ServiceName: cfg.Name, Prometheus: cfg.Metrics.Prometheus})
	if err != nil {
		// telemetry must not keep a function from running
		logger.Error("telemetry is off: it could not be set up", "error", err.Error())
		telemetry = &obs.Telemetry{}
	}
	defer telemetry.Shutdown(2 * time.Second) // nolint: errcheck
	if telemetry.MetricsHandler != nil {
		health.Mux.Handle("GET /metrics", telemetry.MetricsHandler)
	}
	if err := health.Start(cfg.Health.Address); err != nil {
		logger.Error("the gateway could not start", "error", err.Error())
		return 1
	}
	defer health.Stop()
	logger.Info("gateway starting", "version", version, "workload", cfg.Workload.Kind, "health", health.Address)

	// the prepare step, and the environment it leaves to the workload
	env := os.Environ()
	if prepare := cfg.Workload.Prepare; prepare != nil {
		gates.Set(obs.GatePrepared, obs.GatePending, "")
		env, err = supervisor.RunPrepare(ctx, prepare.Command, env, "", prepare.Timeout.Or(0))
		if err != nil {
			if ctx.Err() != nil {
				return 128 + int(syscall.SIGTERM)
			}
			logger.Error("the prepare step failed", "error", err.Error())
			return core.ExitStart
		}
		gates.Set(obs.GatePrepared, obs.GatePassed, "")
	} else {
		gates.Set(obs.GatePrepared, obs.GateSkipped, "")
	}

	if cfg.IsJob() {
		return runJob(ctx, cfg, env, gates, logger)
	}
	return runService(ctx, cfg, env, gates, logger)
}

func runJob(ctx context.Context, cfg *config.Config, env []string, gates *obs.Gates, logger *slog.Logger) int {
	iface := cfg.Interfaces[0]
	var attributes config.JobInterface
	if err := iface.Decode(&attributes); err != nil {
		logger.Error("invalid job interface", "error", err.Error())
		return core.ExitConfig
	}
	opts := job.Options{
		Name: iface.Name, Timeout: attributes.Timeout.Or(0), InputFile: attributes.InputFile, Logger: logger,
	}
	if len(attributes.Input) > 0 {
		// a string is the input as it is; any other value is its JSON form
		opts.Input = attributes.Input
		if text, err := strconv.Unquote(string(attributes.Input)); err == nil {
			opts.Input = []byte(text)
		}
	}
	switch cfg.Workload.Kind {
	case config.KindPython:
		// the function logs at the level of the gateway
		opts.Env = supervisor.SetEnv(worker.PythonEnv(env), "DH_LOG_LEVEL", cfg.Log.Level)
		opts.Argv = worker.PythonJobCommand(opts.Env, cfg.Workload.Handler)
	default:
		opts.Env, opts.Argv = env, cfg.Workload.Command
	}
	// a job has no gates of its own: it is live and ready while it runs
	for _, name := range []string{obs.GateStarted, obs.GateInitialized, obs.GateWarm, obs.GateListening} {
		gates.Set(name, obs.GateSkipped, "")
	}
	return job.Run(ctx, opts)
}

func runService(ctx context.Context, cfg *config.Config, env []string, gates *obs.Gates, logger *slog.Logger) int {
	workload := cfg.Workload
	// the function logs at the level of the gateway
	env = supervisor.SetEnv(worker.PythonEnv(env), "DH_LOG_LEVEL", cfg.Log.Level)
	// fatal receives the exit code of the gateway when it cannot go on
	fatal := make(chan int, 1)
	pool := worker.NewPool(worker.Options{
		Command:     worker.PythonWorkerCommand(env, workload.Handler, workload.Concurrency),
		Env:         env,
		Workers:     workload.Workers,
		InitTimeout: workload.InitTimeout.Or(0),
		Restart:     workload.Restart != "never",
		Logger:      logger,
		OnStarted:   func() { gates.Set(obs.GateStarted, obs.GatePassed, "") },
		OnState: func(state worker.State) {
			switch {
			case state.Ready == state.Total:
				gates.Set(obs.GateInitialized, obs.GatePassed, "")
			case !gates.Started():
				gates.Set(obs.GateInitialized, obs.GatePending, state.Detail)
			case state.Ready > 0:
				// after the start the gateway stays ready with fewer workers
				gates.Set(obs.GateInitialized, obs.GatePassed, fmt.Sprintf("%d of %d workers ready; %s", state.Ready, state.Total, state.Detail))
			default:
				gates.Set(obs.GateInitialized, obs.GateFailed, "no worker is ready; "+state.Detail)
			}
		},
		OnExit: func(_, exitCode int) {
			select {
			case fatal <- exitCode:
			default:
			}
		},
		OnRestartsExhausted: func(workerID int) {
			gates.Kill(fmt.Sprintf("worker %d does not come back", workerID))
		},
	})
	gates.Set(obs.GateStarted, obs.GatePending, "")
	gates.Set(obs.GateInitialized, obs.GatePending, "")
	gates.Set(obs.GateWarm, obs.GateSkipped, "")
	closePool := func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		pool.Close(closeCtx) // nolint: errcheck
	}
	started := make(chan error, 1)
	go func() { started <- pool.Start(ctx) }()
	if err := <-started; err != nil {
		closePool()
		var initErr *worker.InitError
		switch {
		case errors.As(err, &initErr):
			logger.Error("the function could not be initialised", "worker_id", initErr.WorkerID, "error", initErr.Message, "traceback", initErr.Traceback)
			return core.ExitInitFailed
		case ctx.Err() != nil:
			return 0 // asked to stop while starting
		default:
			logger.Error("the workload could not be started", "error", err.Error())
			return core.ExitStart
		}
	}

	maxInFlight := pool.Capacity()
	if workload.MaxInFlight != nil {
		maxInFlight = *workload.MaxInFlight
	}
	gateway, err := pipeline.New(pool, pipeline.Options{
		MaxInFlight:  maxInFlight,
		QueueTimeout: workload.QueueTimeout.Or(10 * time.Second),
		Timeout:      workload.Timeout.Or(0),
		Logger:       logger,
		AccessLog:    cfg.Log.AccessLog,
	})
	if err != nil {
		logger.Error("the gateway could not start", "error", err.Error())
		closePool()
		return 1
	}

	gates.Set(obs.GateListening, obs.GatePending, "")
	var servers []*httpiface.Server
	for _, iface := range cfg.Interfaces {
		var attributes config.HTTPInterface
		if err := iface.Decode(&attributes); err != nil {
			logger.Error("invalid interface", "name", iface.Name, "error", err.Error())
			closePool()
			return core.ExitConfig
		}
		if attributes.Port == 0 {
			attributes.Port = config.DefaultHTTPPort
		}
		maxBodySize := int64(config.DefaultMaxBodySize)
		if attributes.MaxBodySize != nil {
			maxBodySize = int64(*attributes.MaxBodySize)
		}
		server, err := httpiface.New(httpiface.Options{
			Name: iface.Name, Address: fmt.Sprintf(":%d", attributes.Port), MaxBodySize: maxBodySize,
			Pipeline: gateway, Logger: logger,
		})
		if err == nil {
			err = server.Start()
		}
		if err != nil {
			logger.Error("the gateway could not start", "error", err.Error())
			closePool()
			return 1
		}
		servers = append(servers, server)
		logger.Info("interface listening", "kind", iface.Kind, "name", iface.Name, "address", server.Addr())
	}
	gates.Set(obs.GateListening, obs.GatePassed, "")

	exitCode := 0
	select {
	case <-ctx.Done():
		logger.Info("gateway stopping")
	case exitCode = <-fatal:
		logger.Error("the workload exited and is not restarted", "exit_code", exitCode)
		if exitCode == 0 {
			exitCode = 1
		}
	}

	// stop accepting, let the calls in flight finish, then stop the workload
	gates.Drain()
	drainCtx, cancel := context.WithTimeout(context.Background(), cfg.DrainTimeout.Or(20*time.Second))
	defer cancel()
	for _, server := range servers {
		server.Shutdown(drainCtx) // nolint: errcheck
	}
	gateway.Drain(drainCtx)
	closePool()
	logger.Info("gateway stopped")
	return exitCode
}
