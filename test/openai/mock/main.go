// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Command mock runs the scripted stand-in for a server of the OpenAI APIs
// (pkg/iface/openai/openaitest), for the conformance tests of this directory
// and for trying the openai interface by hand:
//
//	go run ./test/openai/mock -address 127.0.0.1:8001 -models my-model
package main

import (
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/openai/openaitest"
)

func main() {
	address := flag.String("address", "127.0.0.1:8001", "where to listen: host:port, or unix:///path")
	models := flag.String("models", "mock-model", "comma-separated names of the models it serves")
	flag.Parse()
	fmt.Fprintf(os.Stderr, "mock OpenAI server on %s, models %s\n", *address, *models)
	network, where := "tcp", *address
	if path, isSocket := strings.CutPrefix(*address, "unix://"); isSocket {
		network, where = "unix", path
		os.Remove(path) // nolint: errcheck
	}
	listener, err := net.Listen(network, where)
	if err == nil {
		if network == "unix" {
			// the gateway, in another container, may run as another user
			os.Chmod(where, 0o666) // nolint: errcheck
		}
		err = http.Serve(listener, openaitest.New(strings.Split(*models, ",")...))
	}
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
