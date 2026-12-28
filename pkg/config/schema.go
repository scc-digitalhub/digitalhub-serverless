// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package config holds the configuration contract of the gateway
// (dh-gateway.yaml): its JSON schema, and the reader that applies the
// environment overrides and checks a file against the schema.
package config

import _ "embed"

// Schema is the JSON schema (draft 2020-12) of the configuration file,
// version 1. It also encodes the supported interface × workload combinations.
//
//go:embed dh-gateway.schema.json
var Schema []byte
