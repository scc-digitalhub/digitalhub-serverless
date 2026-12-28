// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Command sampleworker runs the sample worker of the worker protocol.
//
//	sampleworker                          started by the gateway: the connection is file descriptor 3
//	sampleworker --listen unix:///run/worker.sock
//	sampleworker --listen tcp://127.0.0.1:7000 --concurrency 4
package main

import (
	"flag"
	"os"

	"github.com/scc-digitalhub/digitalhub-serverless/test/worker/sampleworker"
)

func main() {
	opts, _ := sampleworker.FromEnvironment()
	if opts.FD == 0 {
		opts.FD = 3
	}
	flag.IntVar(&opts.FD, "fd", opts.FD, "file descriptor of the connection to the gateway")
	flag.StringVar(&opts.Listen, "listen", opts.Listen, "unix:///path or tcp://host:port to listen on for the gateway, in place of --fd")
	flag.IntVar(&opts.Concurrency, "concurrency", opts.Concurrency, "events handled at the same time")
	flag.Parse()
	os.Exit(sampleworker.Run(opts))
}
