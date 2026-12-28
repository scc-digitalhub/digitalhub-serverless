// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package worker

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
)

// endpoint is where an external worker listens.
type endpoint struct {
	network string // "tcp" or "unix"
	address string // host:port, or the path of the socket
}

func (e endpoint) String() string { return e.network + "://" + e.address }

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

// parseAddress reads workload.address: unix:///path/of/socket or
// tcp://host:port.
func parseAddress(text string) (endpoint, error) {
	if path, found := strings.CutPrefix(text, "unix://"); found {
		if !strings.HasPrefix(path, "/") {
			return endpoint{}, fmt.Errorf("workload.address: the path of a Unix socket must be absolute, as in unix:///run/worker.sock; got %q", text)
		}
		if strings.HasSuffix(path, "/") {
			return endpoint{}, fmt.Errorf("workload.address: the path of a Unix socket names a file, as in unix:///run/worker.sock; got %q", text)
		}
		return endpoint{network: "unix", address: path}, nil
	}
	address, found := strings.CutPrefix(text, "tcp://")
	if !found {
		return endpoint{}, fmt.Errorf("workload.address must be unix:///path or tcp://host:port; got %q", text)
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil || host == "" || port == "" {
		return endpoint{}, fmt.Errorf("workload.address must be unix:///path or tcp://host:port; got %q", text)
	}
	if number, err := strconv.Atoi(port); err != nil || number < 1 || number > 65535 {
		return endpoint{}, fmt.Errorf("workload.address: the port of tcp://host:port is a number from 1 to 65535; got %q", text)
	}
	return endpoint{network: "tcp", address: address}, nil
}

// CheckAddress reports what is wrong with the address of an external worker.
// The protocol has no authentication and no encryption: an address that
// leaves the machine, or the pod, must be asked for with allowRemote.
func CheckAddress(address string, allowRemote bool) error {
	remote, err := parseAddress(address)
	if err != nil {
		return err
	}
	if !remote.local() && !allowRemote {
		return errors.New("workload.address " + address + " is not a loopback address or a Unix socket: the worker protocol is not authenticated and not encrypted, so events would cross the network in the clear. Set workload.allowRemote to true to allow it")
	}
	return nil
}
