// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Command plainproxy is the control of the pass-through benchmarks: the
// reverse proxy of the Go standard library in a process of its own, with
// nothing added. What it costs is what any proxy between client and server
// costs on the machine; what the gateway costs beyond it is the gateway's.
package main

import (
	"flag"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
)

func main() {
	listen := flag.String("listen", "", "address to listen on")
	to := flag.String("to", "", "base URL of the server")
	flag.Parse()

	upstream, err := url.Parse(*to)
	if err == nil && (*listen == "" || upstream.Host == "") {
		err = fmt.Errorf("-listen and -to are required")
	}
	if err == nil {
		proxy := &httputil.ReverseProxy{
			Rewrite: func(request *httputil.ProxyRequest) { request.SetURL(upstream) },
			// as the gateway does: idle connections are kept, bodies are not
			// decompressed, and every write is passed on at once
			Transport:     &http.Transport{MaxIdleConnsPerHost: 1024, DisableCompression: true},
			FlushInterval: -1,
		}
		err = http.ListenAndServe(*listen, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// a server may answer while it still reads the request
			http.NewResponseController(w).EnableFullDuplex() // nolint: errcheck
			proxy.ServeHTTP(w, r)
		}))
	}
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
