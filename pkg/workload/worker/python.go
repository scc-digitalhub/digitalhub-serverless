// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package worker

import (
	"os"
	"path/filepath"
	"strconv"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/supervisor"
)

// PythonInterpreter returns the interpreter of Python workloads: DH_PYTHON
// of env, else python3, which is looked up in the PATH of env.
func PythonInterpreter(env []string) string {
	if python := supervisor.GetEnv(env, "DH_PYTHON"); python != "" {
		return python
	}
	return "python3"
}

// PythonEnv returns env with the dhserverless package on PYTHONPATH. The
// package ships next to the gateway, in <root>/python for an executable at
// <root>/bin/dhgateway; a PYTHONPATH that is already set comes first.
func PythonEnv(env []string) []string {
	executable, err := os.Executable()
	if err != nil {
		return env
	}
	packages := filepath.Join(filepath.Dir(filepath.Dir(executable)), "python")
	if _, err := os.Stat(filepath.Join(packages, "dhserverless")); err != nil {
		return env
	}
	if existing := supervisor.GetEnv(env, "PYTHONPATH"); existing != "" {
		packages = existing + string(os.PathListSeparator) + packages
	}
	return supervisor.SetEnv(env, "PYTHONPATH", packages)
}

// PythonWorkerCommand returns the command lines of the workers of a Python
// function.
func PythonWorkerCommand(env []string, handler string, concurrency int) func(workerID int) []string {
	python := PythonInterpreter(env)
	return func(workerID int) []string {
		return []string{
			python, "-u", "-m", "dhserverless.worker",
			"--handler", handler, "--fd", "3",
			"--worker-id", strconv.Itoa(workerID), "--concurrency", strconv.Itoa(max(concurrency, 1)),
		}
	}
}

// PythonPreloadCommand returns the command line of the process that loads a
// Python function once and forks its workers: it listens on the socket it
// is given, which only the user of the gateway can connect to, and forks a
// worker for each connection of the gateway. It says
// which workers it forked, and how each ended, on file descriptor 3.
func PythonPreloadCommand(env []string, handler string, concurrency int) func(socket string) []string {
	python := PythonInterpreter(env)
	return func(socket string) []string {
		return []string{
			python, "-u", "-m", "dhserverless.worker",
			"--handler", handler, "--preload", "--listen", "unix://" + socket, "--socket-mode", "600", "--report-fd", "3",
			"--concurrency", strconv.Itoa(max(concurrency, 1)),
		}
	}
}

// PythonJobCommand returns the command line that runs a Python function as a
// job.
func PythonJobCommand(env []string, handler string) []string {
	return []string{PythonInterpreter(env), "-u", "-m", "dhserverless.job", "--handler", handler}
}
