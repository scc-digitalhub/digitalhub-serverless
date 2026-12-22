// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package config holds the configuration contract of the gateway
// (dh-gateway.yaml). In phase 0 it is the JSON schema only; the reader and the
// validate command arrive with phase 1.
package config

import _ "embed"

// Schema is the JSON schema (draft 2020-12) of the configuration file,
// version 1. It also encodes the supported interface × workload combinations.
//
//go:embed dh-gateway.schema.json
var Schema []byte
