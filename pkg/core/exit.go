// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package core

// Exit codes of the gateway (docs/design/serverless-gateway.md, section
// 4.4). A job otherwise exits with the code of its workload.
const (
	// ExitInitFailed: the Python handler could not be imported, or
	// init_context failed.
	ExitInitFailed = 2
	// ExitTimeout: the job ran longer than its timeout.
	ExitTimeout = 124
	// ExitConfig: the configuration is invalid.
	ExitConfig = 125
	// ExitStart: the prepare step failed, or the workload could not be started.
	ExitStart = 126
)
