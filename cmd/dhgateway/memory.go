// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"log/slog"
	"math"
	"os"
	"path"
	"runtime/debug"
	"strconv"
	"strings"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/config"
)

// The part of the memory of its container that the gateway takes for its
// own, as a soft limit: near it the garbage collector works harder, and
// nothing fails. The rest is for the workload that runs next to it, or for
// what the Go runtime does not count when the gateway is alone.
const (
	memoryShareWithWorkload = 0.5
	memoryShareAlone        = 0.9
)

// limitMemory sets the memory limit of the Go runtime from the limit of the
// container. GOMEMLIMIT, when it is set, has been read by the runtime and is
// left alone. The limit is that of this process: it is not put in the
// environment, which a workload written in Go would read too.
func limitMemory(cfg *config.Config, logger *slog.Logger) {
	if os.Getenv("GOMEMLIMIT") != "" {
		return
	}
	container, found := containerMemory(os.ReadFile)
	if !found {
		return
	}
	limit := memoryLimit(cfg.Workload, container)
	debug.SetMemoryLimit(limit)
	logger.Debug("memory limit of the gateway", "limit_bytes", limit, "container_bytes", container)
}

// memoryLimit is the share of the memory of the container for the gateway.
func memoryLimit(workload config.Workload, container int64) int64 {
	share := memoryShareWithWorkload
	switch workload.Kind {
	case config.KindServer, config.KindWorker:
		if len(workload.Command) == 0 {
			share = memoryShareAlone // the workload is in another container
		}
	}
	return int64(float64(container) * share)
}

// containerMemory reads the memory limit of the control group this process
// is in, version 2 or 1: the lowest one from its group up. It finds none
// where there are no control groups, and when nothing is limited.
func containerMemory(read func(name string) ([]byte, error)) (int64, bool) {
	groups, err := read("/proc/self/cgroup")
	if err != nil {
		return 0, false
	}
	lowest := int64(math.MaxInt64)
	for _, line := range strings.Split(strings.TrimSpace(string(groups)), "\n") {
		// "0::/path" in version 2, "9:memory:/path" in version 1
		fields := strings.SplitN(line, ":", 3)
		if len(fields) != 3 {
			continue
		}
		root, file := "/sys/fs/cgroup", "memory.max"
		if fields[1] != "" {
			if !strings.Contains(","+fields[1]+",", ",memory,") {
				continue
			}
			root, file = "/sys/fs/cgroup/memory", "memory.limit_in_bytes"
		}
		// In a container the path may be that of the host, which is not
		// there: the root of what is mounted is then its own group.
		for group := path.Clean("/" + fields[2]); ; group = path.Dir(group) {
			if text, err := read(path.Join(root, group, file)); err == nil {
				// "max", which is no number, is no limit
				if limit, err := strconv.ParseInt(strings.TrimSpace(string(text)), 10, 64); err == nil && limit > 0 {
					lowest = min(lowest, limit)
				}
			}
			if group == "/" {
				break
			}
		}
	}
	// version 1 writes no limit as a number near the largest
	return lowest, lowest < 1<<60
}
