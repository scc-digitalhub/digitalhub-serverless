// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/config"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/extproc"
	httpiface "github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/http"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/media"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/mjpeg"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/openai"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/openinference"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/relay"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/rtsp"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/serving"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/websocket"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/workload/server"
)

// abilities is what a workload can do, as its configuration tells: nothing
// is asked of a workload that runs, so that a configuration can be checked
// without starting anything. An interface is put in front of a workload for
// what the workload can do, not for its kind.
type abilities struct {
	// events: the workload takes events and answers them, one call each.
	events bool
	// tensors: the workload takes typed tensors, without their being made
	// into an event.
	tensors bool
	// completes: the workload can be run once, to its end.
	completes bool
	// relays: the workload is a server that speaks a protocol itself. It is
	// reached by pass-through only, on the upstreams it has.
	relays bool
	// http and grpc: the upstreams of a server, each there when the
	// configuration gives its address.
	http bool
	grpc bool
}

// abilitiesOf reads what a workload can do from its configuration. This is
// the one place that knows it for each kind of workload.
func abilitiesOf(workload config.Workload) abilities {
	switch workload.Kind {
	case config.KindPython:
		// a function serves events, and the same function is run as a job
		return abilities{events: true, completes: true}
	case config.KindWorker:
		return abilities{events: true}
	case config.KindCommand:
		return abilities{completes: true}
	case config.KindTVM:
		return abilities{tensors: true}
	case config.KindServer:
		return abilities{relays: true, http: workload.HTTP != "", grpc: workload.GRPC != ""}
	}
	return abilities{}
}

// service is a running interface.
type service interface {
	Shutdown(ctx context.Context) error
}

// backing is what an interface is started with: the workload behind it,
// what that can do, and the pipeline its calls go through.
type backing struct {
	can      abilities
	workload core.Workload
	// the upstreams of a server; each is nil unless can says it is there
	http core.HTTPUpstream
	grpc core.GRPCUpstream
	// platform is the kind of the workload, for an interface that reports it
	platform string
	pipeline *pipeline.Gateway
	// lanes is how many calls the workload takes at a time
	lanes  int
	logger *slog.Logger
}

// newBacking takes from a started workload what its configuration says it
// has. A workload that lacks it is a fault of the gateway, not of the
// configuration.
func newBacking(cfg *config.Config, workload core.Workload, gateway *pipeline.Gateway, lanes int, logger *slog.Logger) (backing, error) {
	with := backing{
		can: abilitiesOf(cfg.Workload), workload: workload, platform: cfg.Workload.Kind,
		pipeline: gateway, lanes: lanes, logger: logger,
	}
	if with.can.http {
		upstream, has := workload.(core.HTTPUpstream)
		if !has {
			return with, fmt.Errorf("a %s workload has no HTTP upstream", cfg.Workload.Kind)
		}
		with.http = upstream
	}
	if with.can.grpc {
		upstream, has := workload.(core.GRPCUpstream)
		if !has {
			return with, fmt.Errorf("a %s workload has no gRPC upstream", cfg.Workload.Kind)
		}
		with.grpc = upstream
	}
	if with.can.tensors {
		// An interface that serves tensors asks the workload it is given
		// for them, call by call, and makes an event of a call when the
		// workload does not take them: that must not be how a workload
		// that is said to take tensors is served.
		if _, has := workload.(core.TensorInvoker); !has {
			return with, fmt.Errorf("a %s workload does not take tensors", cfg.Workload.Kind)
		}
	}
	return with, nil
}

// interfaceKind describes one kind of interface: which workloads it can be
// put in front of, what is checked of its attributes, how it is started, and
// what it asks of the rest of the gateway. What the gateway knows of a kind
// outside the package of the kind is here, with the exceptions that
// interfaceKinds lists.
type interfaceKind struct {
	name string
	// serves reports whether the kind can be put in front of a workload that
	// can do this: the support matrix of section 6.2 of the design. The
	// schema states the same matrix, and a test holds the two together.
	serves func(can abilities) bool
	// check is what the schema cannot say of an interface: its attributes
	// against each other, and against what the workload has. Nil when there
	// is nothing to check.
	check func(iface config.Interface, can abilities) error
	// start starts the interface and returns it with the address, or
	// addresses, it listens on; for a kind that reads a source, with the
	// address of the source. Nil for job, which is not something that is
	// started and stopped next to others: the gateway runs it and ends with
	// it (runJob).
	start func(iface config.Interface, with backing) (service, string, error)
	// reads: the gateway is the client of this kind. It reads a source, and
	// nothing listens.
	reads bool
	// queueTimeout is how long a call waits for capacity where an interface
	// of this kind is, when the configuration does not say: longer or
	// shorter than the default of the gateway, which zero stands for. The
	// workload has one queue for all its interfaces: with several, the
	// longest of their waits is the wait (queueTimeoutOf).
	queueTimeout time.Duration
	// readiness is the protocol whose own check a server behind this kind is
	// held to, when the configuration names no check. Empty for none.
	readiness string
}

// defaultQueueTimeout is how long a call waits for capacity when neither the
// configuration nor an interface says.
const defaultQueueTimeout = 10 * time.Second

// interfaceKinds is every kind of interface this gateway is built with, in
// one place. A kind is added here and in the schema. Besides those two it
// has its name among the constants of pkg/config, and the least
// configuration of it in the test that holds this table and the schema
// together, which fails until it is there.
//
// One thing about a kind is known elsewhere: pkg/config applies DH_HTTP_PORT
// to the interfaces of kind http. It does so to the configuration as it was
// read, before the schema is asked, so that the value is validated with the
// rest; nothing here has run by then.
//
// The order matters in one respect: when interfaces of several kinds that
// name a readiness check are in front of one server, the kind that comes
// first here decides.
var interfaceKinds = []interfaceKind{
	{
		name:   config.InterfaceJob,
		serves: func(can abilities) bool { return can.completes },
	},
	{
		name:   config.InterfaceHTTP,
		serves: func(can abilities) bool { return can.events || can.relays },
		check:  checkRequests,
		start:  startHTTP,
	},
	{
		name:   config.InterfaceOpenInference,
		serves: func(can abilities) bool { return can.events || can.tensors || can.relays },
		check:  checkOpenInference,
		start:  startOpenInference,
		// An inference may take long, and a client of a model server expects
		// to queue for it: the wait for capacity is longer here, as it has
		// always been.
		queueTimeout: 60 * time.Second,
		readiness:    server.ProtocolOpenInference,
	},
	{
		name:      config.InterfaceOpenAI,
		serves:    func(can abilities) bool { return can.relays },
		check:     checkHTTP,
		start:     startOpenAI,
		readiness: server.ProtocolOpenAI,
	},
	{
		name:      config.InterfaceExtProc,
		serves:    func(can abilities) bool { return can.events || can.relays },
		check:     checkExtProc,
		start:     startExtProc,
		readiness: server.ProtocolExtProc,
	},
	{
		name:   config.InterfaceWebSocket,
		serves: func(can abilities) bool { return can.events || can.relays },
		check:  checkWebSocket,
		start:  startWebSocket,
	},
	{
		name:   config.InterfaceRTSP,
		serves: func(can abilities) bool { return can.events },
		check:  checkRTSP,
		start:  startRTSP,
		reads:  true,
	},
	{
		name:   config.InterfaceMJPEG,
		serves: func(can abilities) bool { return can.events },
		check:  checkMJPEG,
		start:  startMJPEG,
		reads:  true,
	},
}

// interfaceKindOf returns the description of a kind.
func interfaceKindOf(name string) (interfaceKind, bool) {
	for _, kind := range interfaceKinds {
		if kind.name == name {
			return kind, true
		}
	}
	return interfaceKind{}, false
}

// checkInterfaces checks every interface of a configuration against its
// description: that its kind can be put in front of the workload, and what
// the schema cannot say of its attributes.
func checkInterfaces(cfg *config.Config) error {
	can := abilitiesOf(cfg.Workload)
	for index, iface := range cfg.Interfaces {
		kind, known := interfaceKindOf(iface.Kind)
		var err error
		switch {
		case !known:
			err = fmt.Errorf("kind %s is not implemented", iface.Kind)
		case !kind.serves(can):
			err = fmt.Errorf("a %s interface cannot be put in front of a %s workload", iface.Kind, cfg.Workload.Kind)
		case kind.check != nil:
			err = kind.check(iface, can)
		}
		var located *attributeError
		switch {
		case errors.As(err, &located):
			return fmt.Errorf("invalid configuration:\n  at /interfaces/%d/%s: %v", index, located.attribute, located.err)
		case err != nil:
			return fmt.Errorf("invalid configuration:\n  at /interfaces/%d: %v", index, err)
		}
	}
	return nil
}

// attributeError is what a check finds wrong with one attribute of an
// interface: the message says where, as the messages of the schema do.
type attributeError struct {
	attribute string
	err       error
}

func (e *attributeError) Error() string { return e.attribute + ": " + e.err.Error() }

// queueTimeoutOf is how long a call waits for capacity when the
// configuration does not say: the longest of the waits of its interfaces,
// each of which is what its kind asks for, and the default of the gateway
// for a kind that asks for nothing. A kind may ask for less than the
// default, and gets it when no other interface asks for more.
func queueTimeoutOf(cfg *config.Config) time.Duration {
	var timeout time.Duration
	for _, iface := range cfg.Interfaces {
		wait := defaultQueueTimeout
		if kind, known := interfaceKindOf(iface.Kind); known && kind.queueTimeout > 0 {
			wait = kind.queueTimeout
		}
		timeout = max(timeout, wait)
	}
	if timeout == 0 {
		return defaultQueueTimeout
	}
	return timeout
}

// readinessOf is the protocol whose check a server is held to when the
// configuration names none: that of the interfaces it is behind, and plain
// HTTP when none of them has one.
func readinessOf(cfg *config.Config) string {
	for _, kind := range interfaceKinds {
		if kind.readiness == "" {
			continue
		}
		for _, iface := range cfg.Interfaces {
			if iface.Kind == kind.name {
				return kind.readiness
			}
		}
	}
	return server.ProtocolHTTP
}

// errInvalidInterface marks a failure to start an interface that is a mistake
// in its configuration.
var errInvalidInterface = errors.New("invalid interface")

func invalid(err error) error {
	return fmt.Errorf("%w: %v", errInvalidInterface, err)
}

// startInterface starts one interface with its description.
func startInterface(iface config.Interface, with backing) (service, string, error) {
	kind, known := interfaceKindOf(iface.Kind)
	if !known || kind.start == nil {
		return nil, "", invalid(fmt.Errorf("kind %s is not implemented", iface.Kind))
	}
	return kind.start(iface, with)
}

// listening starts what a constructor returned, and gives it back with the
// address it listens on, or reads from.
func listening[S interface {
	service
	Start() error
	Addr() string
}](made S, err error) (service, string, error) {
	if err != nil {
		return nil, "", err
	}
	if err := made.Start(); err != nil {
		return nil, "", err
	}
	return made, made.Addr(), nil
}

// http, and openai for what the two share

// checkHTTP is the check of the kinds that relay plain HTTP to a server.
func checkHTTP(iface config.Interface, can abilities) error {
	if can.relays && !can.http {
		return fmt.Errorf("the %s interface relays HTTP to the workload, which has no workload.http", iface.Kind)
	}
	return nil
}

// checkEvents is the check of what the http kind makes events of: that of
// checkHTTP, and the bounds of a body that becomes an event. A body that is relayed has none.
func checkEvents(iface config.Interface, can abilities) error {
	if !can.events {
		return checkHTTP(iface, can)
	}
	var attributes config.HTTPInterface
	if err := iface.Decode(&attributes); err != nil {
		return err
	}
	switch limit := attributes.MaxBodySize; {
	case limit == nil:
	case *limit <= 0:
		return &attributeError{"maxBodySize", fmt.Errorf("a request body is read into memory to become an event, so it needs a limit: at least 1, at most %d (63Mi)",
			config.MaxEventBodySize)}
	case *limit > config.MaxEventBodySize:
		return &attributeError{"maxBodySize", fmt.Errorf("%d bytes is more than a worker can be sent, at most %d (63Mi)", *limit, config.MaxEventBodySize)}
	}
	return nil
}

// checkRequests is the check of the http kind: that of checkEvents, and that
// its route templates can be used.
func checkRequests(iface config.Interface, can abilities) error {
	var attributes config.HTTPInterface
	if err := iface.Decode(&attributes); err != nil {
		return err
	}
	_, err := serving.NewRoutes(attributes.Routes)
	var unusable *serving.RouteError
	if errors.As(err, &unusable) {
		return &attributeError{fmt.Sprintf("routes/%d", unusable.Index), err}
	}
	return checkEvents(iface, can)
}

func startHTTP(iface config.Interface, with backing) (service, string, error) {
	var attributes config.HTTPInterface
	if err := iface.Decode(&attributes); err != nil {
		return nil, "", invalid(err)
	}
	if attributes.Port == 0 {
		attributes.Port = config.DefaultHTTPPort
	}
	address := fmt.Sprintf(":%d", attributes.Port)
	routes, err := serving.NewRoutes(attributes.Routes)
	if err != nil {
		return nil, "", invalid(err)
	}
	if with.can.relays {
		// a server workload: requests are relayed, and a body is bounded
		// only when the configuration says so
		var limit int64
		if attributes.MaxBodySize != nil {
			limit = int64(*attributes.MaxBodySize)
		}
		return listening(relay.NewHTTP(relay.HTTPOptions{
			Kind: httpiface.Kind, Name: iface.Name, Address: address,
			Upstream: with.http, Pipeline: with.pipeline, MaxBodySize: limit, Logger: with.logger,
			Describe: func(request *http.Request) relay.Exchange { return relay.Exchange{Route: routes.Match(request)} },
		}))
	}
	maxBodySize := int64(config.DefaultMaxBodySize)
	if attributes.MaxBodySize != nil {
		maxBodySize = int64(*attributes.MaxBodySize)
	}
	return listening(httpiface.New(httpiface.Options{
		Name: iface.Name, Address: address, MaxBodySize: maxBodySize, Routes: routes,
		Pipeline: with.pipeline, Logger: with.logger,
	}))
}

func startOpenAI(iface config.Interface, with backing) (service, string, error) {
	var attributes config.OpenAIInterface
	if err := iface.Decode(&attributes); err != nil {
		return nil, "", invalid(err)
	}
	if attributes.Port == 0 {
		attributes.Port = config.DefaultHTTPPort
	}
	var limit int64
	if attributes.MaxBodySize != nil {
		limit = int64(*attributes.MaxBodySize)
	}
	return listening(openai.New(openai.Options{
		Name: iface.Name, Address: fmt.Sprintf(":%d", attributes.Port), Upstream: with.http, Pipeline: with.pipeline,
		Observe: attributes.Observe, Provider: attributes.Provider, MaxBodySize: limit, Logger: with.logger,
	}))
}

// openinference

func checkOpenInference(iface config.Interface, can abilities) error {
	configuration, err := openinference.NewConfiguration(iface.Decode)
	switch {
	case err != nil:
		return err
	case !can.relays && (configuration.Translate || configuration.Validate):
		return errors.New("translate and validate apply to a server workload, which is relayed to: with this workload the gateway converts and validates every request itself")
	case !can.relays:
	case configuration.EnableREST && !can.http:
		return errors.New("the REST port is relayed to the workload, which has no workload.http: set it, or set enable_rest to false")
	case configuration.EnableGRPC && configuration.Translate && !can.http:
		return errors.New("translate turns gRPC calls into REST requests to the workload, which has no workload.http")
	case configuration.EnableGRPC && !configuration.Translate && !can.grpc:
		return errors.New("the gRPC port is relayed to the workload, which has no workload.grpc: set it, set enable_grpc to false, or set translate to true to serve gRPC in front of the REST API of the workload")
	}
	return nil
}

func startOpenInference(iface config.Interface, with backing) (service, string, error) {
	configuration, err := openinference.NewConfiguration(iface.Decode)
	if err != nil {
		return nil, "", invalid(err)
	}
	configuration.Name = iface.Name
	var made interface {
		service
		Start() error
		RESTAddr() string
		GRPCAddr() string
	}
	if with.can.relays {
		// in front of a server the protocol is relayed, not served
		made, err = openinference.NewPassThrough(openinference.PassThroughOptions{
			Configuration: configuration, HTTP: with.http, GRPC: with.grpc, Pipeline: with.pipeline, Logger: with.logger,
		})
	} else {
		// the workload is asked for what it knows of its model, and takes
		// tensors when it can: newBacking has seen that it does
		made, err = openinference.New(openinference.Options{
			Configuration: configuration, Workload: with.workload, Pipeline: with.pipeline,
			Platform: with.platform, Logger: with.logger,
		})
	}
	if err != nil {
		return nil, "", err
	}
	if err := made.Start(); err != nil {
		return nil, "", err
	}
	addresses := made.RESTAddr()
	if grpcAddress := made.GRPCAddr(); grpcAddress != "" {
		if addresses != "" {
			addresses += " (REST), " + grpcAddress + " (gRPC)"
		} else {
			addresses = grpcAddress + " (gRPC)"
		}
	}
	return made, addresses, nil
}

// extproc

func checkExtProc(iface config.Interface, can abilities) error {
	switch {
	case !can.relays:
		_, err := extproc.NewConfiguration(iface.Decode)
		return err
	case !can.grpc:
		return errors.New("the extproc interface relays gRPC to the workload, which has no workload.grpc")
	}
	_, err := extproc.NewPassThroughConfiguration(iface.Decode)
	return err
}

func startExtProc(iface config.Interface, with backing) (service, string, error) {
	if with.can.relays {
		// a server workload is the processor: its streams are relayed
		configuration, err := extproc.NewPassThroughConfiguration(iface.Decode)
		if err != nil {
			return nil, "", invalid(err)
		}
		configuration.Name = iface.Name
		return listening(extproc.NewPassThrough(extproc.PassThroughOptions{
			Configuration: configuration, Upstream: with.grpc, Pipeline: with.pipeline, Logger: with.logger,
		}))
	}
	configuration, err := extproc.NewConfiguration(iface.Decode)
	if err != nil {
		return nil, "", invalid(err)
	}
	configuration.Name = iface.Name
	return listening(extproc.New(extproc.Options{Configuration: configuration, Pipeline: with.pipeline, Logger: with.logger}))
}

// websocket

func checkWebSocket(iface config.Interface, can abilities) error {
	switch {
	case !can.relays:
		_, err := websocket.NewConfiguration(iface.Decode)
		return err
	case !can.http:
		return errors.New("the websocket interface relays the connections to the workload, which has no workload.http")
	}
	_, err := websocket.NewPassThroughConfiguration(iface.Decode)
	return err
}

func startWebSocket(iface config.Interface, with backing) (service, string, error) {
	if with.can.relays {
		// a server workload is the WebSocket server: its connections are
		// relayed
		configuration, err := websocket.NewPassThroughConfiguration(iface.Decode)
		if err != nil {
			return nil, "", invalid(err)
		}
		configuration.Name = iface.Name
		return listening(websocket.NewPassThrough(websocket.PassThroughOptions{
			Configuration: configuration, Upstream: with.http, Pipeline: with.pipeline, Logger: with.logger,
		}))
	}
	configuration, err := websocket.NewConfiguration(iface.Decode)
	if err != nil {
		return nil, "", invalid(err)
	}
	configuration.Name = iface.Name
	// as many clients as the workload takes calls, unless the configuration
	// says otherwise: each client had a worker before
	return listening(websocket.New(websocket.Options{
		Configuration: configuration, Pipeline: with.pipeline, MaxClients: with.lanes, Logger: with.logger,
	}))
}

// rtsp and mjpeg: the gateway reads a source, and may write to a sink

func checkRTSP(iface config.Interface, _ abilities) error {
	configuration, err := rtsp.NewConfiguration(iface.Decode)
	if err != nil {
		return err
	}
	_, err = media.NewOutput(configuration.Sink, nil)
	return err
}

func startRTSP(iface config.Interface, with backing) (service, string, error) {
	configuration, err := rtsp.NewConfiguration(iface.Decode)
	if err != nil {
		return nil, "", invalid(err)
	}
	configuration.Name = iface.Name
	return listening(rtsp.New(rtsp.Options{
		Configuration: configuration, Pipeline: with.pipeline, Lanes: with.lanes, Logger: with.logger,
	}))
}

func checkMJPEG(iface config.Interface, _ abilities) error {
	configuration, err := mjpeg.NewConfiguration(iface.Decode)
	if err != nil {
		return err
	}
	_, err = media.NewOutput(configuration.Sink, nil)
	return err
}

func startMJPEG(iface config.Interface, with backing) (service, string, error) {
	configuration, err := mjpeg.NewConfiguration(iface.Decode)
	if err != nil {
		return nil, "", invalid(err)
	}
	configuration.Name = iface.Name
	return listening(mjpeg.New(mjpeg.Options{
		Configuration: configuration, Pipeline: with.pipeline, Lanes: with.lanes, Logger: with.logger,
	}))
}
