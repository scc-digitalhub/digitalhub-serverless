// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Command dhgateway is the DigitalHub serverless gateway: it puts a set of
// interfaces in front of one workload and adds the common functions.
// See docs/design/serverless-gateway.md.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/config"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/extproc"
	httpiface "github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/http"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/job"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/media"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/mjpeg"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/openai"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/openinference"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/relay"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/rtsp"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/websocket"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/obs"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/supervisor"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/workload/server"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/workload/tvm"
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
	case config.KindCommand:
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
	case config.KindWorker:
		if workload.Address == "" {
			break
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
	relayed := workload.Kind == config.KindServer
	for index, iface := range cfg.Interfaces {
		// what the schema cannot say about the attributes of an interface
		var err error
		switch iface.Kind {
		case config.InterfaceHTTP, config.InterfaceOpenAI:
			if relayed && workload.HTTP == "" {
				err = fmt.Errorf("the %s interface relays HTTP to the workload, which has no workload.http", iface.Kind)
			}
		case config.InterfaceOpenInference:
			var configuration *openinference.Configuration
			configuration, err = openinference.NewConfiguration(iface.Decode)
			switch {
			case err != nil:
			case !relayed && (configuration.Translate || configuration.Validate):
				err = errors.New("translate and validate apply to a server workload, which is relayed to: with this workload the gateway converts and validates every request itself")
			case !relayed:
			case configuration.EnableREST && workload.HTTP == "":
				err = errors.New("the REST port is relayed to the workload, which has no workload.http: set it, or set enable_rest to false")
			case configuration.EnableGRPC && configuration.Translate && workload.HTTP == "":
				err = errors.New("translate turns gRPC calls into REST requests to the workload, which has no workload.http")
			case configuration.EnableGRPC && !configuration.Translate && workload.GRPC == "":
				err = errors.New("the gRPC port is relayed to the workload, which has no workload.grpc: set it, set enable_grpc to false, or set translate to true to serve gRPC in front of the REST API of the workload")
			}
		case config.InterfaceExtProc:
			switch {
			case !relayed:
				_, err = extproc.NewConfiguration(iface.Decode)
			case workload.GRPC == "":
				err = errors.New("the extproc interface relays gRPC to the workload, which has no workload.grpc")
			default:
				_, err = extproc.NewPassThroughConfiguration(iface.Decode)
			}
		case config.InterfaceWebSocket:
			switch {
			case !relayed:
				_, err = websocket.NewConfiguration(iface.Decode)
			case workload.HTTP == "":
				err = errors.New("the websocket interface relays the connections to the workload, which has no workload.http")
			default:
				_, err = websocket.NewPassThroughConfiguration(iface.Decode)
			}
		case config.InterfaceMJPEG:
			var configuration *mjpeg.Configuration
			if configuration, err = mjpeg.NewConfiguration(iface.Decode); err == nil {
				_, err = media.NewOutput(configuration.Sink, nil)
			}
		case config.InterfaceRTSP:
			var configuration *rtsp.Configuration
			if configuration, err = rtsp.NewConfiguration(iface.Decode); err == nil {
				_, err = media.NewOutput(configuration.Sink, nil)
			}
		}
		if err != nil {
			return fmt.Errorf("invalid configuration:\n  at /interfaces/%d: %v", index, err)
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
	return runService(ctx, cfg, env, gates, logger, contentCapture(telemetry, logger))
}

// Variables that put the bodies of calls on their spans.
const (
	// contentVariable turns content capture on: "true" or "false".
	contentVariable = "OTEL_TRACING_CONTENT"
	// contentMaxVariable is how much of each body is kept: a number of
	// bytes, or a size such as 8Ki. The default is 8Ki.
	contentMaxVariable = "OTEL_TRACING_CONTENT_MAX_BYTES"
)

// content is what the environment says about the capture of content.
type content struct {
	capture  bool
	maxBytes int
}

// contentCapture reads whether the bodies of calls go on their spans. It is
// off unless asked for, and says so loudly when it is on: bodies hold what
// users send and are answered. A value it cannot read leaves it off, since
// telemetry must not keep a function from running.
func contentCapture(telemetry *obs.Telemetry, logger *slog.Logger) content {
	asked := os.Getenv(contentVariable)
	if asked == "" {
		return content{}
	}
	enabled, err := strconv.ParseBool(asked)
	if err != nil {
		logger.Error("the content of calls is not captured: "+contentVariable+" must be true or false", "value", asked)
		return content{}
	}
	if !enabled {
		return content{}
	}
	if !telemetry.Traces {
		logger.Warn("the content of calls is not captured: " + contentVariable + " is set, but no exporter of traces is configured")
		return content{}
	}
	maxBytes := pipeline.DefaultContentMaxBytes
	if text := os.Getenv(contentMaxVariable); text != "" {
		var size config.Size
		if err := size.UnmarshalJSON([]byte(strconv.Quote(text))); err != nil || size <= 0 || size > 1<<20 {
			logger.Error(contentMaxVariable+" must be a size between 1 and 1Mi, such as 8Ki: the default is used", "value", text)
		} else {
			maxBytes = int(size)
		}
	}
	logger.Warn("the bodies of requests and answers are recorded in the traces ("+contentVariable+"): they may hold prompts and personal data",
		"max_bytes", maxBytes)
	return content{capture: true, maxBytes: maxBytes}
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
		if cfg.Workload.Preload {
			// said, and not refused: the same function may be configured
			// once, for a job and for a service
			logger.Warn("preload has no effect on a job: it runs in one process, which loads the function itself")
		}
	default:
		opts.Env, opts.Argv = env, cfg.Workload.Command
	}
	// a job has no gates of its own: it is live and ready while it runs
	for _, name := range []string{obs.GateStarted, obs.GateInitialized, obs.GateWarm, obs.GateListening} {
		gates.Set(name, obs.GateSkipped, "")
	}
	return job.Run(ctx, opts)
}

// service is a running interface.
type service interface {
	Shutdown(ctx context.Context) error
}

func runService(ctx context.Context, cfg *config.Config, env []string, gates *obs.Gates, logger *slog.Logger, captured content) int {
	// fatal receives the exit code of the gateway when it cannot go on
	fatal := make(chan int, 1)
	gates.Set(obs.GateStarted, obs.GatePending, "")
	gates.Set(obs.GateInitialized, obs.GatePending, "")
	gates.Set(obs.GateWarm, obs.GateSkipped, "")

	var (
		workload    core.Workload
		maxInFlight int
		exitCode    int
		// lanes is how many items of a live source are kept with the
		// workload: as many as it takes calls, when the calls in flight
		// are not bounded by that number
		lanes int
	)
	switch cfg.Workload.Kind {
	case config.KindTVM:
		workload, exitCode = startTVM(cfg, gates, logger)
		// each copy of the model runs one inference at a time: the others queue
		maxInFlight = cfg.Workload.Workers
	case config.KindServer:
		// No bound by default: a server queues and batches on its own, and a
		// limit in front of it would work against that.
		var started *server.Server
		if started, exitCode = startServer(ctx, cfg, env, gates, logger, fatal); started != nil {
			workload = started
		}
	default:
		var pool *worker.Pool
		pool, exitCode = startWorkers(ctx, cfg, env, gates, logger, fatal)
		if pool != nil {
			workload, maxInFlight = pool, pool.Capacity()
			if cfg.Workload.Address != "" {
				// An external worker says how many events it takes each
				// time it is connected to, and may come back with another
				// number. The pool holds each call to what the worker
				// takes now; a bound fixed here, at the first start, would
				// keep a worker that came back larger from being used.
				lanes, maxInFlight = maxInFlight, 0
			}
		}
	}
	if workload == nil {
		return exitCode
	}
	closeWorkload := func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		workload.Close(closeCtx) // nolint: errcheck
	}

	if cfg.Workload.MaxInFlight != nil {
		maxInFlight = *cfg.Workload.MaxInFlight
	}
	// An inference may take long, and a client of a model server expects to
	// queue for it: the wait for capacity is longer where there is an
	// openinference interface, as it has always been.
	queueTimeout := 10 * time.Second
	for _, iface := range cfg.Interfaces {
		if iface.Kind == config.InterfaceOpenInference {
			queueTimeout = 60 * time.Second
		}
	}
	gateway, err := pipeline.New(workload, pipeline.Options{
		MaxInFlight:  maxInFlight,
		QueueTimeout: cfg.Workload.QueueTimeout.Or(queueTimeout),
		Timeout:      cfg.Workload.Timeout.Or(0),
		Logger:       logger,
		AccessLog:    cfg.Log.AccessLog,
		// off unless the environment asks for it
		ContentCapture:  captured.capture,
		ContentMaxBytes: captured.maxBytes,
	})
	if err != nil {
		logger.Error("the gateway could not start", "error", err.Error())
		closeWorkload()
		return 1
	}

	gates.Set(obs.GateListening, obs.GatePending, "")
	// an interface that reads a live source keeps as many items with the
	// workload as the workload takes calls
	if cfg.Workload.MaxInFlight != nil || lanes == 0 {
		lanes = maxInFlight
	}
	lanes = max(lanes, 1)
	var services []service
	for _, iface := range cfg.Interfaces {
		started, address, err := startInterface(cfg, iface, workload, gateway, lanes, logger)
		if err != nil {
			logger.Error("the gateway could not start", "interface", iface.Name, "error", err.Error())
			stopCtx, stopCancel := context.WithTimeout(context.Background(), time.Second)
			stopServices(stopCtx, services)
			stopCancel()
			closeWorkload()
			if errors.Is(err, errInvalidInterface) {
				return core.ExitConfig
			}
			return 1
		}
		services = append(services, started)
		switch iface.Kind {
		case config.InterfaceMJPEG, config.InterfaceRTSP:
			// the gateway is the client of these: nothing listens
			logger.Info("interface reading", "kind", iface.Kind, "name", iface.Name, "source", address)
		default:
			logger.Info("interface listening", "kind", iface.Kind, "name", iface.Name, "address", address)
		}
	}
	gates.Set(obs.GateListening, obs.GatePassed, "")

	exitCode = 0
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
	// The interfaces stop together, each with the whole drain timeout: when it
	// is over, those not done close their connections and so cancel their
	// calls. Those calls get a short grace to unwind before the workload stops.
	drainCtx, cancel := context.WithTimeout(context.Background(), cfg.DrainTimeout.Or(20*time.Second))
	defer cancel()
	stopServices(drainCtx, services)
	deadline, _ := drainCtx.Deadline()
	unwindCtx, unwindCancel := context.WithDeadline(context.Background(), deadline.Add(unwindGrace))
	defer unwindCancel()
	gateway.Drain(unwindCtx)
	closeWorkload()
	logger.Info("gateway stopped")
	return exitCode
}

// unwindGrace is how long the calls cancelled at the end of the drain have to
// return before the workload is stopped under them.
const unwindGrace = 2 * time.Second

// stopServices shuts the services down concurrently, so that one slow to stop
// does not use up the time of the others.
func stopServices(ctx context.Context, services []service) {
	var wg sync.WaitGroup
	for _, running := range services {
		wg.Add(1)
		go func() {
			defer wg.Done()
			running.Shutdown(ctx) // nolint: errcheck
		}()
	}
	wg.Wait()
}

// errInvalidInterface marks a failure to start an interface that is a mistake
// in its configuration.
var errInvalidInterface = errors.New("invalid interface")

// startInterface starts one interface and returns it with the address, or
// addresses, it listens on; for an interface that reads a source, with the
// address of the source. lanes is how many calls the workload takes.
func startInterface(cfg *config.Config, iface config.Interface, workload core.Workload, gateway *pipeline.Gateway, lanes int, logger *slog.Logger) (service, string, error) {
	switch iface.Kind {
	case config.InterfaceHTTP:
		var attributes config.HTTPInterface
		if err := iface.Decode(&attributes); err != nil {
			return nil, "", fmt.Errorf("%w: %v", errInvalidInterface, err)
		}
		if attributes.Port == 0 {
			attributes.Port = config.DefaultHTTPPort
		}
		if upstream, relayed := workload.(core.HTTPUpstream); relayed {
			// a server workload: requests are relayed, and a body is bounded
			// only when the configuration says so
			var limit int64
			if attributes.MaxBodySize != nil {
				limit = int64(*attributes.MaxBodySize)
			}
			server, err := relay.NewHTTP(relay.HTTPOptions{
				Kind: httpiface.Kind, Name: iface.Name, Address: fmt.Sprintf(":%d", attributes.Port),
				Upstream: upstream, Pipeline: gateway, MaxBodySize: limit, Logger: logger,
			})
			if err != nil {
				return nil, "", err
			}
			if err := server.Start(); err != nil {
				return nil, "", err
			}
			return server, server.Addr(), nil
		}
		maxBodySize := int64(config.DefaultMaxBodySize)
		if attributes.MaxBodySize != nil {
			maxBodySize = int64(*attributes.MaxBodySize)
		}
		server, err := httpiface.New(httpiface.Options{
			Name: iface.Name, Address: fmt.Sprintf(":%d", attributes.Port), MaxBodySize: maxBodySize,
			Pipeline: gateway, Logger: logger,
		})
		if err != nil {
			return nil, "", err
		}
		if err := server.Start(); err != nil {
			return nil, "", err
		}
		return server, server.Addr(), nil

	case config.InterfaceOpenAI:
		var attributes config.OpenAIInterface
		if err := iface.Decode(&attributes); err != nil {
			return nil, "", fmt.Errorf("%w: %v", errInvalidInterface, err)
		}
		if attributes.Port == 0 {
			attributes.Port = config.DefaultHTTPPort
		}
		upstream, _ := workload.(core.HTTPUpstream)
		var limit int64
		if attributes.MaxBodySize != nil {
			limit = int64(*attributes.MaxBodySize)
		}
		server, err := openai.New(openai.Options{
			Name: iface.Name, Address: fmt.Sprintf(":%d", attributes.Port), Upstream: upstream, Pipeline: gateway,
			Observe: attributes.Observe, Provider: attributes.Provider, MaxBodySize: limit, Logger: logger,
		})
		if err != nil {
			return nil, "", err
		}
		if err := server.Start(); err != nil {
			return nil, "", err
		}
		return server, server.Addr(), nil

	case config.InterfaceOpenInference:
		configuration, err := openinference.NewConfiguration(iface.Decode)
		if err != nil {
			return nil, "", fmt.Errorf("%w: %v", errInvalidInterface, err)
		}
		configuration.Name = iface.Name
		options := openinference.Options{
			Configuration: configuration, Workload: workload, Pipeline: gateway,
			Platform: cfg.Workload.Kind, Logger: logger,
		}
		// in front of a server the protocol is relayed, not served
		var server interface {
			service
			Start() error
			RESTAddr() string
			GRPCAddr() string
		}
		if cfg.Workload.Kind == config.KindServer {
			server, err = openinference.NewPassThrough(options)
		} else {
			server, err = openinference.New(options)
		}
		if err != nil {
			return nil, "", err
		}
		if err := server.Start(); err != nil {
			return nil, "", err
		}
		addresses := server.RESTAddr()
		if grpcAddress := server.GRPCAddr(); grpcAddress != "" {
			if addresses != "" {
				addresses += " (REST), " + grpcAddress + " (gRPC)"
			} else {
				addresses = grpcAddress + " (gRPC)"
			}
		}
		return server, addresses, nil

	case config.InterfaceExtProc:
		if upstream, relayed := workload.(core.GRPCUpstream); relayed {
			// a server workload is the processor: its streams are relayed
			configuration, err := extproc.NewPassThroughConfiguration(iface.Decode)
			if err != nil {
				return nil, "", fmt.Errorf("%w: %v", errInvalidInterface, err)
			}
			configuration.Name = iface.Name
			server, err := extproc.NewPassThrough(extproc.PassThroughOptions{Configuration: configuration, Upstream: upstream, Pipeline: gateway, Logger: logger})
			if err != nil {
				return nil, "", err
			}
			if err := server.Start(); err != nil {
				return nil, "", err
			}
			return server, server.Addr(), nil
		}
		configuration, err := extproc.NewConfiguration(iface.Decode)
		if err != nil {
			return nil, "", fmt.Errorf("%w: %v", errInvalidInterface, err)
		}
		configuration.Name = iface.Name
		server, err := extproc.New(extproc.Options{Configuration: configuration, Pipeline: gateway, Logger: logger})
		if err != nil {
			return nil, "", err
		}
		if err := server.Start(); err != nil {
			return nil, "", err
		}
		return server, server.Addr(), nil

	case config.InterfaceWebSocket:
		if upstream, relayed := workload.(core.HTTPUpstream); relayed {
			// a server workload is the WebSocket server: its connections
			// are relayed
			configuration, err := websocket.NewPassThroughConfiguration(iface.Decode)
			if err != nil {
				return nil, "", fmt.Errorf("%w: %v", errInvalidInterface, err)
			}
			configuration.Name = iface.Name
			server, err := websocket.NewPassThrough(websocket.PassThroughOptions{Configuration: configuration, Upstream: upstream, Pipeline: gateway, Logger: logger})
			if err != nil {
				return nil, "", err
			}
			if err := server.Start(); err != nil {
				return nil, "", err
			}
			return server, server.Addr(), nil
		}
		configuration, err := websocket.NewConfiguration(iface.Decode)
		if err != nil {
			return nil, "", fmt.Errorf("%w: %v", errInvalidInterface, err)
		}
		configuration.Name = iface.Name
		// as many clients as the workload takes calls, unless the
		// configuration says otherwise: each client had a worker before
		server, err := websocket.New(websocket.Options{Configuration: configuration, Pipeline: gateway, MaxClients: lanes, Logger: logger})
		if err != nil {
			return nil, "", err
		}
		if err := server.Start(); err != nil {
			return nil, "", err
		}
		return server, server.Addr(), nil

	case config.InterfaceMJPEG:
		configuration, err := mjpeg.NewConfiguration(iface.Decode)
		if err != nil {
			return nil, "", fmt.Errorf("%w: %v", errInvalidInterface, err)
		}
		configuration.Name = iface.Name
		server, err := mjpeg.New(mjpeg.Options{Configuration: configuration, Pipeline: gateway, Lanes: lanes, Logger: logger})
		if err != nil {
			return nil, "", err
		}
		if err := server.Start(); err != nil {
			return nil, "", err
		}
		return server, server.Addr(), nil

	case config.InterfaceRTSP:
		configuration, err := rtsp.NewConfiguration(iface.Decode)
		if err != nil {
			return nil, "", fmt.Errorf("%w: %v", errInvalidInterface, err)
		}
		configuration.Name = iface.Name
		server, err := rtsp.New(rtsp.Options{Configuration: configuration, Pipeline: gateway, Lanes: lanes, Logger: logger})
		if err != nil {
			return nil, "", err
		}
		if err := server.Start(); err != nil {
			return nil, "", err
		}
		return server, server.Addr(), nil
	}
	return nil, "", fmt.Errorf("%w: kind %s is not implemented", errInvalidInterface, iface.Kind)
}

// startTVM loads the model into the gateway. It returns the workload, or nil
// and the exit code of the gateway.
func startTVM(cfg *config.Config, gates *obs.Gates, logger *slog.Logger) (core.Workload, int) {
	gates.Set(obs.GateStarted, obs.GatePassed, "the model runs inside the gateway")
	gates.Set(obs.GateInitialized, obs.GatePending, "loading the model")
	model, err := tvm.New(tvm.Options{
		ModelDir: cfg.Workload.ModelDir, NumThreads: cfg.Workload.NumThreads, Workers: cfg.Workload.Workers, Logger: logger,
	})
	if err != nil {
		logger.Error("the model could not be loaded", "error", err.Error())
		return nil, core.ExitInitFailed
	}
	gates.Set(obs.GateInitialized, obs.GatePassed, "")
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
		Protocol:    server.ProtocolHTTP,
	}
	// what "ready" means when the configuration does not say: the protocol
	// of the interface the server is behind
	kinds := make([]string, len(cfg.Interfaces))
	for index, iface := range cfg.Interfaces {
		kinds[index] = iface.Kind
	}
	switch {
	case slices.Contains(kinds, config.InterfaceOpenInference):
		options.Protocol = server.ProtocolOpenInference
	case slices.Contains(kinds, config.InterfaceOpenAI):
		options.Protocol = server.ProtocolOpenAI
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
func startServer(ctx context.Context, cfg *config.Config, env []string, gates *obs.Gates, logger *slog.Logger, fatal chan<- int) (*server.Server, int) {
	names := map[server.Gate]string{
		server.GateStarted: obs.GateStarted, server.GateInitialized: obs.GateInitialized, server.GateWarm: obs.GateWarm,
	}
	options := serverOptions(cfg, env)
	options.Logger = logger
	options.OnGate = func(gate server.Gate, state server.State, detail string) {
		if ctx.Err() != nil {
			// the gateway is stopping: a server that leaves is not a failure
			return
		}
		gates.Set(names[gate], obs.GateState(state), detail)
	}
	options.OnExit = func(exitCode int) {
		select {
		case fatal <- exitCode:
		default:
		}
	}
	options.OnRestartsExhausted = func() { gates.Kill("the server does not come back") }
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
func startWorkers(ctx context.Context, cfg *config.Config, env []string, gates *obs.Gates, logger *slog.Logger, fatal chan<- int) (*worker.Pool, int) {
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
		InitTimeout:  workload.InitTimeout.Or(0),
		Restart:      workload.Restart != "never",
		Logger:       logger,
		OnStarted: func() {
			if !external {
				// for an external worker the gate is the connection,
				// which the state below reports with its address
				gates.Set(obs.GateStarted, obs.GatePassed, "")
			}
		},
		OnState: func(state worker.State) {
			if ctx.Err() != nil {
				// the gateway is stopping: workers that leave are not a failure
				return
			}
			if external {
				// what is started is the connection: the worker is not
				// the gateway's to start
				switch {
				case state.Connected > 0:
					gates.Set(obs.GateStarted, obs.GatePassed, "connected to "+workload.Address)
				case gates.Started():
					gates.Set(obs.GateStarted, obs.GateFailed, state.Detail)
				default:
					gates.Set(obs.GateStarted, obs.GatePending, state.Detail)
				}
			}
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
