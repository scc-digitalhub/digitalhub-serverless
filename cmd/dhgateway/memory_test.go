// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"testing"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/config"
)

func TestTheMemoryOfTheContainerIsRead(t *testing.T) {
	for name, c := range map[string]struct {
		files map[string]string
		want  int64 // zero for no limit
	}{
		"no control groups": {nil, 0},
		"version 2, a group of its own": {map[string]string{
			"/proc/self/cgroup": "0::/\n", "/sys/fs/cgroup/memory.max": "536870912\n",
		}, 536870912},
		"version 2, the path of the host": {map[string]string{
			"/proc/self/cgroup": "0::/kubepods/pod1/abc\n", "/sys/fs/cgroup/memory.max": "536870912\n",
		}, 536870912},
		"version 2, the lowest on the way up": {map[string]string{
			"/proc/self/cgroup":                 "0::/pod/one\n",
			"/sys/fs/cgroup/pod/one/memory.max": "max\n",
			"/sys/fs/cgroup/pod/memory.max":     "1000000\n",
			"/sys/fs/cgroup/memory.max":         "2000000\n",
		}, 1000000},
		"version 2, no limit": {map[string]string{
			"/proc/self/cgroup": "0::/\n", "/sys/fs/cgroup/memory.max": "max\n",
		}, 0},
		"version 1": {map[string]string{
			"/proc/self/cgroup":                                      "9:cpu,cpuacct:/a\n8:memory:/docker/abc\n",
			"/sys/fs/cgroup/memory/memory.limit_in_bytes":            "9223372036854771712\n",
			"/sys/fs/cgroup/memory/docker/abc/memory.limit_in_bytes": "268435456\n",
		}, 268435456},
		"version 1, no limit": {map[string]string{
			"/proc/self/cgroup": "8:memory:/\n", "/sys/fs/cgroup/memory/memory.limit_in_bytes": "9223372036854771712\n",
		}, 0},
	} {
		limit, found := containerMemory(func(name string) ([]byte, error) {
			if text, has := c.files[name]; has {
				return []byte(text), nil
			}
			return nil, os.ErrNotExist
		})
		if found != (c.want != 0) || found && limit != c.want {
			t.Errorf("%s: %d, %v", name, limit, found)
		}
	}
}

func TestTheGatewaySharesItsMemoryWithTheWorkloadNextToIt(t *testing.T) {
	for name, c := range map[string]struct {
		workload config.Workload
		want     int64
	}{
		"a function":         {config.Workload{Kind: config.KindPython}, 500},
		"a model":            {config.Workload{Kind: config.KindTVM}, 500},
		"a managed server":   {config.Workload{Kind: config.KindServer, Command: []string{"s"}}, 500},
		"an external server": {config.Workload{Kind: config.KindServer}, 900},
		"an external worker": {config.Workload{Kind: config.KindWorker, Address: "unix:///w.sock"}, 900},
	} {
		if got := memoryLimit(c.workload, 1000); got != c.want {
			t.Errorf("%s: %d of 1000, expected %d", name, got, c.want)
		}
	}
}
