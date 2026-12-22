// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package supervisor

import (
	"bytes"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// BecomeSubreaper makes the gateway the parent of the orphans of its children
// and collects them when they exit, so that no zombie is left when the
// gateway is the main process of a container.
//
// Processes the gateway started itself are waited for by their owners and are
// never collected here: see reapOrphans.
func BecomeSubreaper() error {
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return err
	}
	signals := make(chan os.Signal, 16)
	signal.Notify(signals, syscall.SIGCHLD)
	go func() {
		for range signals {
			reapOrphans()
		}
	}()
	return nil
}

// reapOrphans collects every exited child of the gateway that it did not
// start itself. One pass takes them all, so signals that arrived together and
// were delivered once lose nothing.
//
// It holds the reaping lock, which Start holds from before the fork until the
// pid is recorded: a child of ours that exits at once is already recorded
// when a pass looks at it, and is left to its owner.
func reapOrphans() {
	reaping.Lock()
	defer reaping.Unlock()
	self := os.Getpid()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || isStarted(pid) {
			continue
		}
		if parent, zombie := processState(pid); !zombie || parent != self {
			continue
		}
		var status syscall.WaitStatus
		syscall.Wait4(pid, &status, syscall.WNOHANG, nil) // nolint: errcheck
	}
}

// processState reads /proc/<pid>/stat and returns the parent of the process
// and whether it has exited and waits to be collected.
func processState(pid int) (parent int, zombie bool) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, false
	}
	// "pid (command) state ppid ...": the command may contain spaces and parentheses
	end := bytes.LastIndexByte(data, ')')
	if end < 0 {
		return 0, false
	}
	fields := bytes.Fields(data[end+1:])
	if len(fields) < 2 {
		return 0, false
	}
	parent, err = strconv.Atoi(string(fields[1]))
	if err != nil {
		return 0, false
	}
	return parent, len(fields[0]) == 1 && fields[0][0] == 'Z'
}
