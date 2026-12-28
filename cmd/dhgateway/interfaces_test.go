// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/config"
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
		"extproc":                   {`{"kind": "extproc"}`, 10 * time.Second, server.ProtocolHTTP},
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
