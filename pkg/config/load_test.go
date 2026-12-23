// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func noEnv(string) string { return "" }

func TestParseEveryValidExample(t *testing.T) {
	for _, path := range configFiles(t, "valid") {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Parse(data, noEnv); err != nil {
			t.Errorf("%s: %v", filepath.Base(path), err)
		}
	}
}

func TestParseAppliesDefaults(t *testing.T) {
	config, err := Parse([]byte("version: 1\nworkload: {kind: python, handler: 'handler:handler'}\ninterfaces: [{kind: http}]\n"), noEnv)
	if err != nil {
		t.Fatal(err)
	}
	if config.Workload.Workers != 1 || config.Workload.Concurrency != 1 {
		t.Errorf("Expected one worker handling one call, got %d and %d", config.Workload.Workers, config.Workload.Concurrency)
	}
	if config.Health.Address != ":8082" || config.Log.Level != "info" {
		t.Errorf("Unexpected defaults: %+v %+v", config.Health, config.Log)
	}
	if config.Interfaces[0].Name != "http" || config.IsJob() {
		t.Errorf("Unexpected interface: %+v", config.Interfaces[0])
	}
	if config.Workload.QueueTimeout.Or(10*time.Second) != 10*time.Second {
		t.Error("Expected the fallback for an unset duration")
	}
}

func TestParseTypedValues(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "valid", "python-full.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	config, err := Parse(data, noEnv)
	if err != nil {
		t.Fatal(err)
	}
	if got := config.Workload.Timeout.Or(0); got != 90*time.Second {
		t.Errorf("timeout: expected 1m30s, got %s", got)
	}
	if got := config.Workload.Prepare.Timeout.Or(0); got != 10*time.Minute || len(config.Workload.Prepare.Command) != 2 {
		t.Errorf("prepare: %+v", config.Workload.Prepare)
	}
	var http HTTPInterface
	if err := config.Interfaces[0].Decode(&http); err != nil {
		t.Fatal(err)
	}
	if http.Port != 8080 || http.MaxBodySize == nil || *http.MaxBodySize != 16<<20 {
		t.Errorf("http interface: %+v", http)
	}
	if config.Interfaces[0].Name != "api" || !config.Metrics.Prometheus || !config.Log.AccessLog {
		t.Errorf("Unexpected values: %+v", config)
	}
}

func TestParseJob(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "valid", "command-job.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	config, err := Parse(data, noEnv)
	if err != nil {
		t.Fatal(err)
	}
	var job JobInterface
	if err := config.Interfaces[0].Decode(&job); err != nil {
		t.Fatal(err)
	}
	if !config.IsJob() || job.Timeout.Or(0) != 2*time.Hour || !strings.Contains(string(job.Input), "dataset") {
		t.Errorf("Unexpected job: %+v", job)
	}
}

func TestParseReportsProblemsAPersonCanActOn(t *testing.T) {
	for file, expected := range map[string]string{
		"python-without-handler.yaml":          "at /workload: missing property 'handler'",
		"python-unknown-key.yaml":              "at /workload: additional properties 'maxWorkers' not allowed",
		"bad-port.yaml":                        "at /interfaces/0/port: maximum",
		"matrix-server-with-events.yaml":       "at /interfaces/0/kind: value must be one of",
		"interface-attributes-wrapper.yaml":    "additional properties 'attributes' not allowed",
		"matrix-job-with-other-interface.yaml": "at /interfaces: maxItems",
	} {
		data, err := os.ReadFile(filepath.Join("testdata", "invalid", file))
		if err != nil {
			t.Fatal(err)
		}
		_, err = Parse(data, noEnv)
		if err == nil || !strings.Contains(err.Error(), expected) {
			t.Errorf("%s: expected an error containing %q, got: %v", file, expected, err)
		}
	}
}

func TestParseNamesEveryUnknownProperty(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "invalid", "previous-function-format.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = Parse(data, noEnv)
	if err == nil {
		t.Fatal("Expected an error")
	}
	// the validator names the properties in no fixed order
	for _, name := range []string{"'apiVersion'", "'kind'", "'spec'", "not allowed"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("Expected the error to name %s, got: %v", name, err)
		}
	}
}

func TestParseCapsTheBodySizeOfEvents(t *testing.T) {
	config := "version: 1\nworkload: {kind: python, handler: 'h:h'}\ninterfaces: [{kind: http, maxBodySize: SIZE}]\n"
	if _, err := Parse([]byte(strings.Replace(config, "SIZE", "63Mi", 1)), noEnv); err != nil {
		t.Errorf("63Mi fits a frame: %v", err)
	}
	// too large for a frame, and no limit at all
	for _, size := range []string{"200Mi", "0"} {
		_, err := Parse([]byte(strings.Replace(config, "SIZE", size, 1)), noEnv)
		if err == nil || !strings.Contains(err.Error(), "/interfaces/0/maxBodySize") {
			t.Errorf("Expected a maxBodySize of %s to be refused for a worker, got: %v", size, err)
		}
	}
}

func TestParseRejectsDuplicateInterfaceNames(t *testing.T) {
	_, err := Parse([]byte("version: 1\nworkload: {kind: python, handler: 'h:h'}\ninterfaces: [{kind: http}, {kind: http, port: 8081}]\n"), noEnv)
	if err == nil || !strings.Contains(err.Error(), "used by another interface") {
		t.Errorf("Expected a duplicate name error, got: %v", err)
	}
}

func TestEnvironmentOverrides(t *testing.T) {
	env := map[string]string{"DH_HANDLER": "other:run", "DH_WORKERS": "3", "DH_HTTP_PORT": "9090", "DH_HEALTH_ADDR": "127.0.0.1:9999",
		"DH_LOG_LEVEL": "DEBUG", "DH_METRICS_PROMETHEUS": "true"}
	config, err := Parse([]byte("version: 1\nworkload: {kind: python, handler: 'handler:handler'}\ninterfaces: [{kind: http}]\n"),
		func(name string) string { return env[name] })
	if err != nil {
		t.Fatal(err)
	}
	var http HTTPInterface
	config.Interfaces[0].Decode(&http) // nolint: errcheck
	if config.Workload.Handler != "other:run" || config.Workload.Workers != 3 || http.Port != 9090 ||
		config.Health.Address != "127.0.0.1:9999" || config.Log.Level != "debug" || !config.Metrics.Prometheus {
		t.Errorf("Overrides not applied: %+v, port %d", config, http.Port)
	}
	if _, err := Parse([]byte("version: 1\nworkload: {kind: python, handler: 'h:h'}\ninterfaces: [{kind: http}]\n"),
		func(name string) string { return map[string]string{"DH_WORKERS": "many"}[name] }); err == nil {
		t.Error("Expected an error for a non-numeric DH_WORKERS")
	}
	if _, err := Parse([]byte("version: 1\nworkload: {kind: python, handler: 'h:h'}\ninterfaces: [{kind: http}]\n"),
		func(name string) string { return map[string]string{"DH_METRICS_PROMETHEUS": "maybe"}[name] }); err == nil {
		t.Error("Expected an error for a DH_METRICS_PROMETHEUS that is not a boolean")
	}
}

func TestTheUpstreamOfTheEnvironment(t *testing.T) {
	// in a file with a server workload, it replaces where the server is
	env := map[string]string{"DH_UPSTREAM": "http://127.0.0.1:9100"}
	config, err := Parse([]byte("version: 1\nworkload: {kind: server, http: 'http://127.0.0.1:1', grpc: '127.0.0.1:2'}\ninterfaces: [{kind: openai}]\n"),
		func(name string) string { return env[name] })
	if err != nil {
		t.Fatal(err)
	}
	if config.Workload.HTTP != "http://127.0.0.1:9100" || config.Workload.GRPC != "127.0.0.1:2" {
		t.Errorf("Workload: %+v", config.Workload)
	}
	// it is validated as the value of the file is
	env["DH_UPSTREAM"] = "ftp://somewhere"
	if _, err := Parse([]byte("version: 1\nworkload: {kind: server, http: 'http://127.0.0.1:1'}\ninterfaces: [{kind: http}]\n"),
		func(name string) string { return env[name] }); err == nil {
		t.Error("Expected an error for an upstream that is not HTTP")
	}
	// it means nothing to a function
	env["DH_UPSTREAM"] = "http://127.0.0.1:9100"
	config, err = Parse([]byte("version: 1\nworkload: {kind: python, handler: 'h:h'}\ninterfaces: [{kind: http}]\n"),
		func(name string) string { return env[name] })
	if err != nil || config.Workload.HTTP != "" {
		t.Errorf("A function was given an upstream: %+v, %v", config.Workload, err)
	}

	// without a file, it is an http interface in front of that server
	t.Setenv("DH_CONFIG", "")
	t.Setenv("DH_HANDLER", "")
	t.Setenv("DH_UPSTREAM", "unix:///run/app.sock")
	if _, statErr := os.Stat(DefaultPath); statErr == nil {
		t.Skip("this machine has a configuration file at the default path")
	}
	config, err = Load("")
	if err != nil {
		t.Fatal(err)
	}
	if config.Workload.Kind != KindServer || config.Workload.HTTP != "unix:///run/app.sock" || len(config.Interfaces) != 1 || config.Interfaces[0].Kind != InterfaceHTTP {
		t.Errorf("Configuration: %+v", config)
	}
}

func TestLoadWithoutAFileUsesTheHandlerOfTheEnvironment(t *testing.T) {
	t.Setenv("DH_CONFIG", "")
	t.Setenv("DH_HANDLER", "main:serve")
	if _, err := os.Stat(DefaultPath); err == nil {
		t.Skip("a configuration file exists at the default path")
	}
	config, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if config.Workload.Handler != "main:serve" || config.Interfaces[0].Kind != InterfaceHTTP {
		t.Errorf("Unexpected configuration: %+v", config)
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Error("Expected an error for an explicit path that does not exist")
	}
}

func TestSizes(t *testing.T) {
	for text, expected := range map[string]Size{`4096`: 4096, `"4Mi"`: 4 << 20, `"500k"`: 500000, `"1Gi"`: 1 << 30, `"12"`: 12} {
		var size Size
		if err := size.UnmarshalJSON([]byte(text)); err != nil || size != expected {
			t.Errorf("%s: expected %d, got %d, %v", text, expected, size, err)
		}
	}
}
