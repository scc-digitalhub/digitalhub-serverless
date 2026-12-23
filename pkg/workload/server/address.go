// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
)

// endpoint is where a server listens: a TCP address or a Unix socket.
type endpoint struct {
	network string // "tcp" or "unix"
	address string // host:port, or the path of the socket
	// base is the URL requests are sent to, for HTTP; nil for gRPC.
	base *url.URL
}

func (e endpoint) String() string {
	if e.network == "unix" {
		return "unix://" + e.address
	}
	return e.address
}

// local reports whether the endpoint cannot be reached from outside the
// machine, or the pod: a Unix socket, or a loopback address.
func (e endpoint) local() bool {
	if e.network == "unix" {
		return true
	}
	host, _, err := net.SplitHostPort(e.address)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// parseHTTP reads workload.http: http://host:port, with an optional path
// that is put before the path of every request, or unix:///path/of/socket.
func parseHTTP(text string) (endpoint, error) {
	if path, found := strings.CutPrefix(text, "unix://"); found {
		if !strings.HasPrefix(path, "/") {
			return endpoint{}, fmt.Errorf("workload.http: the path of a Unix socket must be absolute, as in unix:///run/server.sock; got %q", text)
		}
		// the host of the URL is only what the workload sees as Host when
		// the client sent none
		return endpoint{network: "unix", address: path, base: &url.URL{Scheme: "http", Host: "localhost"}}, nil
	}
	parsed, err := url.Parse(text)
	if err != nil || parsed.Scheme != "http" || parsed.Host == "" {
		return endpoint{}, fmt.Errorf("workload.http must be http://host:port or unix:///path; got %q", text)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" || parsed.User != nil {
		return endpoint{}, fmt.Errorf("workload.http takes a host, a port and a path only; got %q", text)
	}
	address := parsed.Host
	if parsed.Port() == "" {
		address = net.JoinHostPort(parsed.Hostname(), "80")
	}
	return endpoint{network: "tcp", address: address, base: parsed}, nil
}

// parseGRPC reads workload.grpc: host:port or unix:///path/of/socket.
func parseGRPC(text string) (endpoint, error) {
	if path, found := strings.CutPrefix(text, "unix://"); found {
		if !strings.HasPrefix(path, "/") {
			return endpoint{}, fmt.Errorf("workload.grpc: the path of a Unix socket must be absolute, as in unix:///run/server.sock; got %q", text)
		}
		return endpoint{network: "unix", address: path}, nil
	}
	if strings.Contains(text, "://") {
		return endpoint{}, fmt.Errorf("workload.grpc must be host:port or unix:///path; got %q", text)
	}
	if _, _, err := net.SplitHostPort(text); err != nil {
		return endpoint{}, fmt.Errorf("workload.grpc must be host:port or unix:///path; got %q", text)
	}
	return endpoint{network: "tcp", address: text}, nil
}

// CheckAddresses says whether the addresses of a server workload can be
// used: each must be well formed and, unless allowRemote, a loopback address
// or a Unix socket. An empty address is not checked.
func CheckAddresses(httpAddress, grpcAddress string, allowRemote bool) error {
	if httpAddress == "" && grpcAddress == "" {
		return errors.New("a server workload needs workload.http, workload.grpc or both")
	}
	check := func(name string, target endpoint) error {
		if allowRemote || target.local() {
			return nil
		}
		return fmt.Errorf("%s is %s, which is not a loopback address or a Unix socket: the gateway reaches a workload in its own pod. Set workload.allowRemote to true to allow it", name, target)
	}
	if httpAddress != "" {
		target, err := parseHTTP(httpAddress)
		if err != nil {
			return err
		}
		if err := check("workload.http", target); err != nil {
			return err
		}
	}
	if grpcAddress != "" {
		target, err := parseGRPC(grpcAddress)
		if err != nil {
			return err
		}
		if err := check("workload.grpc", target); err != nil {
			return err
		}
	}
	return nil
}
