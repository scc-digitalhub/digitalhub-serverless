// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
	"sigs.k8s.io/yaml"
)

// DefaultPath is where the configuration is read from when neither the flag
// nor DH_CONFIG gives a path.
const DefaultPath = "/etc/dh/dh-gateway.yaml"

// Defaults of the configuration.
const (
	DefaultHealthAddress = ":8082"
	DefaultHTTPPort      = 8080
	DefaultMaxBodySize   = 4 << 20
	// MaxEventBodySize is the largest body an event can carry to a worker: a
	// frame of the worker protocol, less the room of its header.
	MaxEventBodySize = (64 - 1) << 20
)

var compiled = sync.OnceValues(func() (*jsonschema.Schema, error) {
	document, err := jsonschema.UnmarshalJSON(bytes.NewReader(Schema))
	if err != nil {
		return nil, err
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("dh-gateway.schema.json", document); err != nil {
		return nil, err
	}
	return compiler.Compile("dh-gateway.schema.json")
})

// Load reads the configuration for a run: the file at path when it exists,
// else a configuration made from the environment (DH_HANDLER for a Python
// function, DH_UPSTREAM for a server to relay to), then the overrides of the
// environment. An empty path means DH_CONFIG, else DefaultPath.
func Load(path string) (*Config, error) {
	explicit := path != ""
	if path == "" {
		path = os.Getenv("DH_CONFIG")
		explicit = path != ""
	}
	if path == "" {
		path = DefaultPath
	}
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
	case os.IsNotExist(err) && !explicit && os.Getenv("DH_HANDLER") != "":
		// standalone use: a Python function on an http interface, no file
		data = []byte(`{"version": 1, "workload": {"kind": "python", "handler": "handler:handler"}, "interfaces": [{"kind": "http"}]}`)
	case os.IsNotExist(err) && !explicit && os.Getenv("DH_UPSTREAM") != "":
		// standalone use: an http interface in front of a server, no file
		data = []byte(`{"version": 1, "workload": {"kind": "server", "http": "http://127.0.0.1:1"}, "interfaces": [{"kind": "http"}]}`)
	default:
		return nil, fmt.Errorf("reading the configuration: %w", err)
	}
	return Parse(data, os.Getenv)
}

// Parse validates a configuration in YAML or JSON, applies the overrides that
// getenv gives (nil for none) and the defaults.
func Parse(data []byte, getenv func(string) string) (*Config, error) {
	asJSON, err := yaml.YAMLToJSON(data)
	if err != nil {
		return nil, fmt.Errorf("the configuration is not valid YAML: %w", err)
	}
	if getenv != nil {
		if asJSON, err = override(asJSON, getenv); err != nil {
			return nil, err
		}
	}
	if err := Validate(asJSON); err != nil {
		return nil, err
	}
	config := &Config{}
	if err := json.Unmarshal(asJSON, config); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}
	return config, config.applyDefaults()
}

// Validate checks a configuration, as JSON, against the schema.
func Validate(asJSON []byte) error {
	schema, err := compiled()
	if err != nil {
		return fmt.Errorf("internal error: the configuration schema does not compile: %w", err)
	}
	instance, err := jsonschema.UnmarshalJSON(bytes.NewReader(asJSON))
	if err != nil {
		return fmt.Errorf("the configuration is not valid: %w", err)
	}
	err = schema.Validate(instance)
	var invalid *jsonschema.ValidationError
	if errors.As(err, &invalid) {
		return errors.New("invalid configuration:\n" + strings.Join(problems(invalid), "\n"))
	}
	return err
}

// problems lists the leaves of a validation error, which are the messages a
// person can act on: "at /workload: missing property 'handler'".
func problems(invalid *jsonschema.ValidationError) []string {
	seen := map[string]bool{}
	printer := message.NewPrinter(language.English)
	var collect func(*jsonschema.ValidationError)
	collect = func(current *jsonschema.ValidationError) {
		if len(current.Causes) == 0 {
			location := "/" + strings.Join(current.InstanceLocation, "/")
			seen[fmt.Sprintf("  at %s: %s", location, current.ErrorKind.LocalizedString(printer))] = true
			return
		}
		for _, cause := range current.Causes {
			collect(cause)
		}
	}
	collect(invalid)
	lines := make([]string, 0, len(seen))
	for line := range seen {
		lines = append(lines, line)
	}
	sort.Strings(lines)
	return lines
}

// override applies the environment variables of standalone use to the raw
// configuration, before validation, so that they are validated too.
func override(asJSON []byte, getenv func(string) string) ([]byte, error) {
	var raw map[string]any
	if err := json.Unmarshal(asJSON, &raw); err != nil {
		return asJSON, nil // not an object: validation reports it
	}
	changed := false
	integer := func(name string) (int, bool, error) {
		value := getenv(name)
		if value == "" {
			return 0, false, nil
		}
		number, err := strconv.Atoi(value)
		if err != nil {
			return 0, false, fmt.Errorf("%s must be a number, got %q", name, value)
		}
		return number, true, nil
	}
	if workload, ok := raw["workload"].(map[string]any); ok && workload["kind"] == KindPython {
		if handler := getenv("DH_HANDLER"); handler != "" {
			workload["handler"], changed = handler, true
		}
		workers, set, err := integer("DH_WORKERS")
		if err != nil {
			return nil, err
		}
		if set {
			workload["workers"], changed = workers, true
		}
	}
	if workload, ok := raw["workload"].(map[string]any); ok && workload["kind"] == KindServer {
		if upstream := getenv("DH_UPSTREAM"); upstream != "" {
			workload["http"], changed = upstream, true
		}
	}
	port, set, err := integer("DH_HTTP_PORT")
	if err != nil {
		return nil, err
	}
	if interfaces, ok := raw["interfaces"].([]any); ok && set {
		for _, entry := range interfaces {
			if iface, ok := entry.(map[string]any); ok && iface["kind"] == InterfaceHTTP {
				iface["port"], changed = port, true
			}
		}
	}
	if address := getenv("DH_HEALTH_ADDR"); address != "" {
		raw["health"], changed = map[string]any{"address": address}, true
	}
	if level := getenv("DH_LOG_LEVEL"); level != "" {
		log, _ := raw["log"].(map[string]any)
		if log == nil {
			log = map[string]any{}
		}
		log["level"] = strings.ToLower(level)
		raw["log"], changed = log, true
	}
	if value := getenv("DH_METRICS_PROMETHEUS"); value != "" {
		enabled, err := strconv.ParseBool(value)
		if err != nil {
			return nil, fmt.Errorf("DH_METRICS_PROMETHEUS must be true or false, got %q", value)
		}
		raw["metrics"], changed = map[string]any{"prometheus": enabled}, true
	}
	if !changed {
		return asJSON, nil
	}
	return json.Marshal(raw)
}

func (c *Config) applyDefaults() error {
	if c.Health.Address == "" {
		c.Health.Address = DefaultHealthAddress
	}
	if c.Log.Level == "" {
		c.Log.Level = "info"
	}
	if c.Workload.Kind == KindPython || c.Workload.Kind == KindWorker {
		c.Workload.Workers = max(c.Workload.Workers, 1)
		c.Workload.Concurrency = max(c.Workload.Concurrency, 1)
	}
	if c.Workload.Kind == KindTVM {
		c.Workload.Workers = max(c.Workload.Workers, 1)
	}
	names := map[string]bool{}
	for index := range c.Interfaces {
		iface := &c.Interfaces[index]
		if iface.Name == "" {
			iface.Name = iface.Kind
		}
		if names[iface.Name] {
			return fmt.Errorf("invalid configuration:\n  at /interfaces/%d: the name %q is used by another interface", index, iface.Name)
		}
		names[iface.Name] = true
		// an http body reaches a worker as one frame
		eventPath := c.Workload.Kind == KindPython || c.Workload.Kind == KindWorker
		if iface.Kind == InterfaceHTTP && eventPath {
			var attributes HTTPInterface
			if err := iface.Decode(&attributes); err != nil {
				return fmt.Errorf("invalid configuration:\n  at /interfaces/%d: %w", index, err)
			}
			if attributes.MaxBodySize != nil && *attributes.MaxBodySize <= 0 {
				return fmt.Errorf("invalid configuration:\n  at /interfaces/%d/maxBodySize: a request body is read into memory to become an event, so it needs a limit: at least 1, at most %d (63Mi)",
					index, MaxEventBodySize)
			}
			if attributes.MaxBodySize != nil && *attributes.MaxBodySize > MaxEventBodySize {
				return fmt.Errorf("invalid configuration:\n  at /interfaces/%d/maxBodySize: %d bytes is more than a worker can be sent, at most %d (63Mi)",
					index, *attributes.MaxBodySize, MaxEventBodySize)
			}
		}
	}
	return nil
}

// IsJob reports whether the configuration is a job: the workload is run to
// completion and there is no other interface.
func (c *Config) IsJob() bool {
	return len(c.Interfaces) == 1 && c.Interfaces[0].Kind == InterfaceJob
}
