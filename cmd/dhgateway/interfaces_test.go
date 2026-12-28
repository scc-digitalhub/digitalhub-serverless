// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/config"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/obs"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/workload/server"
)

// The least that the schema takes for a workload of each kind, and for an
// interface of each kind.
var (
	leastWorkloads = map[string]string{
		config.KindPython:  `{"kind": "python", "handler": "module:function"}`,
		config.KindWorker:  `{"kind": "worker", "command": ["worker"]}`,
		config.KindServer:  `{"kind": "server", "http": "http://127.0.0.1:9000", "grpc": "127.0.0.1:9001"}`,
		config.KindCommand: `{"kind": "command", "command": ["run"]}`,
		config.KindTVM:     `{"kind": "tvm", "modelDir": "/models"}`,
	}
	leastInterfaces = map[string]string{
		config.InterfaceJob:           `{"kind": "job"}`,
		config.InterfaceHTTP:          `{"kind": "http"}`,
		config.InterfaceOpenAI:        `{"kind": "openai"}`,
		config.InterfaceOpenInference: `{"kind": "openinference"}`,
		config.InterfaceExtProc:       `{"kind": "extproc"}`,
		config.InterfaceWebSocket:     `{"kind": "websocket", "websocket_addr": ":9090"}`,
		config.InterfaceRTSP:          `{"kind": "rtsp", "rtsp_url": "rtsp://camera/stream"}`,
		config.InterfaceMJPEG:         `{"kind": "mjpeg", "url": "http://camera/stream"}`,
	}
)

// schemaKinds reads the kinds of workload and of interface the schema names.
func schemaKinds(t *testing.T) (workloads, interfaces []string) {
	t.Helper()
	var schema struct {
		Defs map[string]struct {
			Properties struct {
				Kind struct {
					Enum []string `json:"enum"`
				} `json:"kind"`
			} `json:"properties"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(config.Schema, &schema); err != nil {
		t.Fatal(err)
	}
	workloads, interfaces = schema.Defs["workload"].Properties.Kind.Enum, schema.Defs["interface"].Properties.Kind.Enum
	if len(workloads) == 0 || len(interfaces) == 0 {
		t.Fatalf("The schema names no kinds where they are looked for: workloads %v, interfaces %v", workloads, interfaces)
	}
	return workloads, interfaces
}

func sorted(values []string) []string {
	values = slices.Clone(values)
	sort.Strings(values)
	return values
}

func keys(of map[string]string) []string {
	var names []string
	for name := range of {
		names = append(names, name)
	}
	return sorted(names)
}

func TestTheSchemaAndTheTableNameTheSameKinds(t *testing.T) {
	workloads, interfaces := schemaKinds(t)
	var described []string
	for _, kind := range interfaceKinds {
		if slices.Contains(described, kind.name) {
			t.Errorf("The kind %s is described twice", kind.name)
		}
		described = append(described, kind.name)
		if kind.serves == nil {
			t.Errorf("The kind %s does not say which workloads it serves", kind.name)
		}
		// a job is run, the others are started
		if (kind.start == nil) != (kind.name == config.InterfaceJob) {
			t.Errorf("The kind %s: start is %v", kind.name, kind.start != nil)
		}
		// two kinds read a source, and nothing listens for them
		if reads := kind.name == config.InterfaceRTSP || kind.name == config.InterfaceMJPEG; kind.reads != reads {
			t.Errorf("The kind %s is said to read a source: %v", kind.name, kind.reads)
		}
	}
	if !slices.Equal(sorted(described), sorted(interfaces)) {
		t.Errorf("The table describes %v, the schema names %v", sorted(described), sorted(interfaces))
	}
	// and this test knows them all: a kind added to the schema is tried below
	if !slices.Equal(keys(leastInterfaces), sorted(interfaces)) || !slices.Equal(keys(leastWorkloads), sorted(workloads)) {
		t.Errorf("The test has interfaces %v and workloads %v, the schema %v and %v",
			keys(leastInterfaces), keys(leastWorkloads), sorted(interfaces), sorted(workloads))
	}
	for _, name := range workloads {
		var workload config.Workload
		if err := json.Unmarshal([]byte(leastWorkloads[name]), &workload); err != nil {
			t.Fatal(err)
		}
		if abilitiesOf(workload) == (abilities{}) {
			t.Errorf("A %s workload is said to be able to do nothing", name)
		}
	}
}

func TestTheSchemaAndTheTableAgreeOnEveryPair(t *testing.T) {
	// The support matrix is written twice: in the schema, which is what
	// others test against, and in the table, as what each interface needs
	// of a workload. This holds the two together.
	workloads, interfaces := schemaKinds(t)
	accepted := map[string]bool{}
	for _, workloadKind := range workloads {
		var workload config.Workload
		if err := json.Unmarshal([]byte(leastWorkloads[workloadKind]), &workload); err != nil {
			t.Fatal(err)
		}
		can := abilitiesOf(workload)
		for _, interfaceName := range interfaces {
			kind, described := interfaceKindOf(interfaceName)
			if !described {
				t.Errorf("The kind %s is not described", interfaceName)
				continue
			}
			document := `{"version": 1, "workload": ` + leastWorkloads[workloadKind] + `, "interfaces": [` + leastInterfaces[interfaceName] + `]}`
			err := config.Validate([]byte(document))
			if err != nil && !strings.Contains(err.Error(), "/interfaces/0/kind") {
				t.Errorf("%s with %s is refused by the schema for something else than the pair: %v", workloadKind, interfaceName, err)
				continue
			}
			if (err == nil) != kind.serves(can) {
				t.Errorf("%s with %s: the schema accepts it: %v; the table says that it is served: %v", workloadKind, interfaceName, err == nil, kind.serves(can))
			}
			if err == nil {
				accepted[workloadKind], accepted[interfaceName] = true, true
				// and the check of a configuration does not refuse the pair;
				// what it says of attributes the least interface lacks is
				// another matter
				cfg, err := config.Parse([]byte(document), nil)
				if err != nil {
					t.Errorf("%s with %s: %v", workloadKind, interfaceName, err)
				} else if err := checkInterfaces(cfg); err != nil && strings.Contains(err.Error(), "cannot be put in front") {
					t.Errorf("%s with %s is taken by the schema and refused by the table: %v", workloadKind, interfaceName, err)
				}
			}
		}
	}
	for _, name := range append(slices.Clone(workloads), interfaces...) {
		if !accepted[name] {
			t.Errorf("Nothing is accepted with %s", name)
		}
	}
}

func TestAnInterfaceIsCheckedAgainstWhatTheWorkloadHas(t *testing.T) {
	for name, c := range map[string]struct{ workload, iface, want string }{
		"http without an HTTP upstream":      {`{"kind": "server", "grpc": "127.0.0.1:9001"}`, `{"kind": "http"}`, "the http interface relays HTTP to the workload, which has no workload.http"},
		"openai without an HTTP upstream":    {`{"kind": "server", "grpc": "127.0.0.1:9001"}`, `{"kind": "openai"}`, "the openai interface relays HTTP to the workload, which has no workload.http"},
		"extproc without a gRPC upstream":    {`{"kind": "server", "http": "http://127.0.0.1:9000"}`, `{"kind": "extproc"}`, "the extproc interface relays gRPC to the workload, which has no workload.grpc"},
		"websocket without an HTTP upstream": {`{"kind": "server", "grpc": "127.0.0.1:9001"}`, `{"kind": "websocket", "websocket_addr": ":9090"}`, "the websocket interface relays the connections to the workload, which has no workload.http"},
		"openinference REST without HTTP":    {`{"kind": "server", "grpc": "127.0.0.1:9001"}`, `{"kind": "openinference"}`, "the REST port is relayed to the workload, which has no workload.http"},
		"openinference gRPC without gRPC":    {`{"kind": "server", "http": "http://127.0.0.1:9000"}`, `{"kind": "openinference"}`, "the gRPC port is relayed to the workload, which has no workload.grpc"},
		"translate with a function":          {`{"kind": "python", "handler": "m:f"}`, `{"kind": "openinference", "translate": true}`, "translate and validate apply to a server workload"},
		"with all it needs":                  {`{"kind": "server", "http": "http://127.0.0.1:9000", "grpc": "127.0.0.1:9001"}`, `{"kind": "openinference"}`, ""},
	} {
		cfg, err := config.Parse([]byte(`{"version": 1, "workload": `+c.workload+`, "interfaces": [`+c.iface+`]}`), nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		err = checkInterfaces(cfg)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v", name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), "invalid configuration:\n  at /interfaces/0: "+c.want)):
			t.Errorf("%s: the check says %v", name, err)
		}
	}
}

func TestWhatAnInterfaceAsksOfTheGateway(t *testing.T) {
	for name, c := range map[string]struct {
		interfaces   string
		queueTimeout time.Duration
		readiness    string
	}{
		"http":                      {`{"kind": "http"}`, 10 * time.Second, server.ProtocolHTTP},
		"openai":                    {`{"kind": "openai"}`, 10 * time.Second, server.ProtocolOpenAI},
		"openinference":             {`{"kind": "openinference"}`, 60 * time.Second, server.ProtocolOpenInference},
		"extproc":                   {`{"kind": "extproc"}`, 10 * time.Second, server.ProtocolExtProc},
		"openinference, then http":  {`{"kind": "openinference"}, {"kind": "http", "port": 8090}`, 60 * time.Second, server.ProtocolOpenInference},
		"openai and openinference":  {`{"kind": "openai", "port": 8090}, {"kind": "openinference"}`, 60 * time.Second, server.ProtocolOpenInference},
		"openinference, and openai": {`{"kind": "openinference"}, {"kind": "openai", "port": 8090}`, 60 * time.Second, server.ProtocolOpenInference},
	} {
		cfg, err := config.Parse([]byte(`{"version": 1, "workload": `+leastWorkloads[config.KindServer]+`, "interfaces": [`+c.interfaces+`]}`), nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := queueTimeoutOf(cfg); got != c.queueTimeout {
			t.Errorf("%s: a call waits %s for capacity, not %s", name, got, c.queueTimeout)
		}
		if got := readinessOf(cfg); got != c.readiness {
			t.Errorf("%s: the server is held to the check of %q, not %q", name, got, c.readiness)
		}
		if got := serverOptions(cfg, nil).Protocol; got != c.readiness {
			t.Errorf("%s: the options of the server have %q", name, got)
		}
	}
}

func TestTheBodyOfAnEventIsBounded(t *testing.T) {
	// A body that becomes an event is read into memory and sent to a worker
	// in one frame. What matters is that the workload takes events, not
	// which kind it is; a body that is relayed has no such bound.
	for name, c := range map[string]struct{ workload, size, want string }{
		"a function, what a frame holds": {leastWorkloads[config.KindPython], `"63Mi"`, ""},
		"a function, the default":        {leastWorkloads[config.KindPython], ``, ""},
		"a function, too much":           {leastWorkloads[config.KindPython], `"200Mi"`, "209715200 bytes is more than a worker can be sent, at most 66060288 (63Mi)"},
		"a function, no limit":           {leastWorkloads[config.KindPython], `0`, "a request body is read into memory to become an event, so it needs a limit: at least 1, at most 66060288 (63Mi)"},
		"a worker, too much":             {leastWorkloads[config.KindWorker], `"200Mi"`, "209715200 bytes is more than a worker can be sent, at most 66060288 (63Mi)"},
		"a worker, no limit":             {leastWorkloads[config.KindWorker], `0`, "a request body is read into memory to become an event, so it needs a limit"},
		"a server, any size":             {leastWorkloads[config.KindServer], `"200Mi"`, ""},
		"a server, no limit":             {leastWorkloads[config.KindServer], `0`, ""},
	} {
		// another interface first: the message names the one at fault
		limited := `{"kind": "http"}`
		if c.size != "" {
			limited = `{"kind": "http", "maxBodySize": ` + c.size + `}`
		}
		document := `{"version": 1, "workload": ` + c.workload + `, "interfaces": [{"kind": "http", "name": "other", "port": 8090}, ` + limited + `]}`
		cfg, err := config.Parse([]byte(document), nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		err = supported(cfg)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v", name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), "invalid configuration:\n  at /interfaces/1/maxBodySize: "+c.want)):
			t.Errorf("%s: the check says %v", name, err)
		}
	}
}

func TestRouteTemplatesAreChecked(t *testing.T) {
	for routes, want := range map[string]string{
		`["/items/{id}", "/items/last", "/files/{path...}", "/{$}"]`: "",
		`["/items", "/items/{id"]`:                                   `at /interfaces/0/routes/1: "/items/{id" is not a route template that can be used`,
		`["/{a}/x", "/y/{b}"]`:                                       `at /interfaces/0/routes/1: "/y/{b}" is not a route template that can be used`,
	} {
		for _, workload := range []string{config.KindPython, config.KindServer} {
			cfg, err := config.Parse([]byte(`{"version": 1, "workload": `+leastWorkloads[workload]+`, "interfaces": [{"kind": "http", "routes": `+routes+`}]}`), nil)
			if err != nil {
				t.Fatalf("%s: %v", routes, err)
			}
			err = checkInterfaces(cfg)
			if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
				t.Errorf("%s in front of %s: the check says %v", routes, workload, err)
			}
		}
	}
}

func TestAWorkerIsReplacedOnlyWhenItIsStartedAgain(t *testing.T) {
	for workload, want := range map[string]string{
		`{"kind": "python", "handler": "m:f", "abandonTimeout": "10s"}`:                      "",
		`{"kind": "python", "handler": "m:f", "abandonTimeout": "10s", "restart": "always"}`: "",
		`{"kind": "python", "handler": "m:f", "abandonTimeout": "0s", "restart": "never"}`:   "",
		`{"kind": "python", "handler": "m:f", "abandonTimeout": "10s", "restart": "never"}`:  "with restart: never no process is replaced",
		`{"kind": "worker", "command": ["w"], "abandonTimeout": "10s", "restart": "never"}`:  "with restart: never no process is replaced",
		`{"kind": "worker", "address": "unix:///run/w.sock", "abandonTimeout": "10s"}`:       "is not the gateway's to replace",
		`{"kind": "worker", "address": "unix:///run/w.sock", "abandonTimeout": "0s"}`:        "",
	} {
		cfg, err := config.Parse([]byte(`{"version": 1, "workload": `+workload+`, "interfaces": [{"kind": "http"}]}`), nil)
		if err != nil {
			t.Fatalf("%s: %v", workload, err)
		}
		err = supported(cfg)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), "at /workload/abandonTimeout: ") || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: the check says %v", workload, err)
		}
	}
}

func TestAKindMayAskForAShorterWaitThanTheDefault(t *testing.T) {
	// as if http asked for five seconds
	for index := range interfaceKinds {
		if interfaceKinds[index].name == config.InterfaceHTTP {
			interfaceKinds[index].queueTimeout = 5 * time.Second
			defer func() { interfaceKinds[index].queueTimeout = 0 }()
		}
	}
	for interfaces, want := range map[string]time.Duration{
		`{"kind": "http"}`: 5 * time.Second,
		`{"kind": "http"}, {"kind": "http", "name": "other", "port": 8090}`: 5 * time.Second,
		// the workload has one queue: an interface that asks for nothing has the default, and the longest wait is the wait
		`{"kind": "http"}, {"kind": "extproc", "port": 5051}`: 10 * time.Second,
		`{"kind": "extproc", "port": 5051}, {"kind": "http"}`: 10 * time.Second,
		`{"kind": "http"}, {"kind": "openinference"}`:         60 * time.Second,
		`{"kind": "openinference"}, {"kind": "extproc"}`:      60 * time.Second,
		`{"kind": "extproc"}`:                                 10 * time.Second,
	} {
		cfg, err := config.Parse([]byte(`{"version": 1, "workload": `+leastWorkloads[config.KindServer]+`, "interfaces": [`+interfaces+`]}`), nil)
		if err != nil {
			t.Fatalf("%s: %v", interfaces, err)
		}
		if got := queueTimeoutOf(cfg); got != want {
			t.Errorf("%s: a call waits %s for capacity, not %s", interfaces, got, want)
		}
	}
}

// bare is a workload that is nothing but a workload.
type bare struct{}

func (bare) Invoke(context.Context, *core.Event) (*core.Response, error) {
	return nil, core.ErrUnsupported
}
func (bare) Ready(context.Context) error { return nil }
func (bare) Close(context.Context) error { return nil }

// upstreams is a workload that has both upstreams of a server.
type upstreams struct{ bare }

func (upstreams) Transport() http.RoundTripper { return http.DefaultTransport }
func (upstreams) BaseURL() *url.URL            { return &url.URL{Scheme: "http", Host: "127.0.0.1:9000"} }
func (upstreams) Conn() *grpc.ClientConn       { return nil }

// typed is a workload that takes tensors.
type typed struct{ bare }

func (typed) Infer(context.Context, *core.InferRequest) (*core.InferResponse, error) {
	return nil, core.ErrUnsupported
}

func TestAnInterfaceIsStartedWithWhatTheWorkloadIsSaidToHave(t *testing.T) {
	parse := func(workload string) *config.Config {
		cfg, err := config.Parse([]byte(`{"version": 1, "workload": `+workload+`, "interfaces": [{"kind": "openinference"}]}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	// A workload that lacks what its configuration says it has is a fault
	// of the gateway: it is said, and no interface is started on a path the
	// configuration did not ask for.
	for name, c := range map[string]struct {
		workload string
		started  core.Workload
		want     string
	}{
		"no HTTP upstream":       {`{"kind": "server", "http": "http://127.0.0.1:9000"}`, bare{}, "a server workload has no HTTP upstream"},
		"no gRPC upstream":       {`{"kind": "server", "grpc": "127.0.0.1:9001"}`, bare{}, "a server workload has no gRPC upstream"},
		"no tensors":             {leastWorkloads[config.KindTVM], bare{}, "a tvm workload does not take tensors"},
		"a function":             {leastWorkloads[config.KindPython], bare{}, ""},
		"a server with both":     {leastWorkloads[config.KindServer], upstreams{}, ""},
		"a model in the gateway": {leastWorkloads[config.KindTVM], typed{}, ""},
	} {
		_, err := newBacking(parse(c.workload), c.started, nil, 1, nil)
		if (c.want == "") != (err == nil) || (err != nil && err.Error() != c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// only what the configuration names is handed on
	with, err := newBacking(parse(`{"kind": "server", "http": "http://127.0.0.1:9000"}`), upstreams{}, nil, 3, nil)
	if err != nil || with.http == nil || with.grpc != nil || with.lanes != 3 || with.platform != config.KindServer || !with.can.relays {
		t.Errorf("A server with an HTTP address only is given %+v, %v", with, err)
	}
}

func TestAWorkloadReportsNothingOnceTheGatewayIsStopping(t *testing.T) {
	state := func(gates *obs.Gates, name string) obs.GateState {
		for _, gate := range gates.Status().Gates {
			if gate.Name == name {
				return gate.State
			}
		}
		t.Fatalf("no gate %s", name)
		return ""
	}
	gates := obs.NewGates(nil)
	ctx, stop := context.WithCancel(context.Background())
	fatal := make(chan int, 1)
	report := reporter{ctx: ctx, gates: gates, fatal: fatal}

	report.gate(obs.GateInitialized, obs.GatePending, "loading")
	if got := state(gates, obs.GateInitialized); got != obs.GatePending {
		t.Errorf("While the gateway runs, the gate is %s", got)
	}
	if report.started() {
		t.Error("The workload is said to have been started")
	}

	// A workload that leaves while the gateway stops has not failed: what
	// it says of its gates from then on is not taken.
	stop()
	report.gate(obs.GateInitialized, obs.GateFailed, "the worker exited")
	report.gate(obs.GateStarted, obs.GatePassed, "")
	if state(gates, obs.GateInitialized) != obs.GatePending || state(gates, obs.GateStarted) != obs.GateWaiting {
		t.Errorf("Gates were set while the gateway was stopping: %+v", gates.Status().Gates)
	}

	// that it exited is still heard, once, and without waiting for a reader
	report.exited(3)
	report.exited(4)
	if code := <-fatal; code != 3 || len(fatal) != 0 {
		t.Errorf("The exit code is %d, with %d more waiting", code, len(fatal))
	}
	report.lost("the worker does not come back")
	if gates.Live() {
		t.Error("A workload that does not come back leaves the gateway live")
	}
}
