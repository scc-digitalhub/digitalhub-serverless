// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"sigs.k8s.io/yaml"
)

func compileSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	document, err := jsonschema.UnmarshalJSON(bytes.NewReader(Schema))
	if err != nil {
		t.Fatalf("The schema is not valid JSON: %v", err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("dh-gateway.schema.json", document); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile("dh-gateway.schema.json")
	if err != nil {
		t.Fatalf("The schema does not compile: %v", err)
	}
	return schema
}

// validateFile validates a YAML configuration file against the schema.
func validateFile(t *testing.T, schema *jsonschema.Schema, path string) error {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	asJSON, err := yaml.YAMLToJSON(data)
	if err != nil {
		t.Fatalf("%s is not valid YAML: %v", path, err)
	}
	instance, err := jsonschema.UnmarshalJSON(bytes.NewReader(asJSON))
	if err != nil {
		t.Fatal(err)
	}
	return schema.Validate(instance)
}

func configFiles(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("testdata", dir, "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatalf("No configuration files in testdata/%s", dir)
	}
	return files
}

func TestValidConfigurations(t *testing.T) {
	schema := compileSchema(t)
	for _, path := range configFiles(t, "valid") {
		t.Run(filepath.Base(path), func(t *testing.T) {
			if err := validateFile(t, schema, path); err != nil {
				t.Errorf("Expected a valid configuration: %v", err)
			}
		})
	}
}

func TestInvalidConfigurations(t *testing.T) {
	schema := compileSchema(t)
	for _, path := range configFiles(t, "invalid") {
		t.Run(filepath.Base(path), func(t *testing.T) {
			err := validateFile(t, schema, path)
			if err == nil {
				t.Fatalf("Expected the schema to reject this configuration")
			}
			t.Logf("Rejected: %v", err)
		})
	}
}
