// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// procStats sums the CPU time and resident memory of a process and all its
// descendants.
type procStats struct {
	cpuSeconds float64
	rssBytes   int64
	// pssBytes is the memory of the processes with each page that several
	// of them share counted once, in parts: what the group really holds.
	// It is read on Linux, where the resident size of every process that
	// was forked from another counts the pages they share again; zero where
	// it cannot be read.
	pssBytes  int64
	processes int
}

// procInfo is one process of the system.
type procInfo struct {
	pid, parent int
	cpuSeconds  float64
	rssBytes    int64
}

// groupStats measures the process tree rooted at pid: a target and the
// workers it started, whatever their process groups. It reads /proc where
// there is one (Linux), and asks ps elsewhere.
func groupStats(pid int) (procStats, error) {
	var (
		all []procInfo
		err error
	)
	if _, statErr := os.Stat("/proc/self/stat"); statErr == nil {
		all, err = processesProc()
	} else {
		all, err = processesPs()
	}
	if err != nil {
		return procStats{}, err
	}
	children := map[int][]procInfo{}
	var stats procStats
	for _, process := range all {
		children[process.parent] = append(children[process.parent], process)
		if process.pid == pid {
			stats.cpuSeconds, stats.rssBytes, stats.processes = process.cpuSeconds, process.rssBytes, 1
		}
	}
	if stats.processes == 0 {
		return stats, fmt.Errorf("no process %d", pid)
	}
	members := []int{pid}
	pending := []int{pid}
	for len(pending) > 0 {
		parent := pending[0]
		pending = pending[1:]
		for _, child := range children[parent] {
			stats.cpuSeconds += child.cpuSeconds
			stats.rssBytes += child.rssBytes
			stats.processes++
			pending = append(pending, child.pid)
			members = append(members, child.pid)
		}
	}
	for _, member := range members {
		shared, known := proportionalBytes(member)
		if !known {
			stats.pssBytes = 0
			break
		}
		stats.pssBytes += shared
	}
	return stats, nil
}

// proportionalBytes reads the proportional set size of a process: its own
// pages, and its part of those it shares. Linux has it.
func proportionalBytes(pid int) (int64, bool) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/smaps_rollup", pid))
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, found := strings.CutPrefix(line, "Pss:"); found {
			kilobytes, err := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), "kB")), 10, 64)
			if err != nil {
				return 0, false
			}
			return kilobytes * 1024, true
		}
	}
	return 0, false
}

// linuxClockTicks is USER_HZ, which is 100 on every Linux architecture Go supports.
const linuxClockTicks = 100

func processesProc() ([]procInfo, error) {
	entries, err := filepath.Glob("/proc/[0-9]*/stat")
	if err != nil {
		return nil, err
	}
	var all []procInfo
	for _, entry := range entries {
		data, err := os.ReadFile(entry)
		if err != nil {
			continue // the process ended
		}
		// the command, in parentheses, may contain spaces: fields follow the last ")"
		text := string(data)
		begin, end := strings.Index(text, " "), strings.LastIndex(text, ")")
		if begin < 0 || end < 0 {
			continue
		}
		pid, _ := strconv.Atoi(text[:begin])
		fields := strings.Fields(text[end+1:])
		// fields[0] is field 3 (state) of proc(5): ppid is 4, utime 14, stime 15, rss 24
		if len(fields) < 22 {
			continue
		}
		parent, _ := strconv.Atoi(fields[1])
		utime, _ := strconv.ParseFloat(fields[11], 64)
		stime, _ := strconv.ParseFloat(fields[12], 64)
		rssPages, _ := strconv.ParseInt(fields[21], 10, 64)
		all = append(all, procInfo{
			pid: pid, parent: parent,
			cpuSeconds: (utime + stime) / linuxClockTicks,
			rssBytes:   rssPages * int64(os.Getpagesize()),
		})
	}
	return all, nil
}

func processesPs() ([]procInfo, error) {
	out, err := exec.Command("ps", "-A", "-o", "pid=,ppid=,rss=,time=").Output()
	if err != nil {
		return nil, err
	}
	var all []procInfo
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 4 {
			continue
		}
		pid, _ := strconv.Atoi(fields[0])
		parent, _ := strconv.Atoi(fields[1])
		rssKB, _ := strconv.ParseInt(fields[2], 10, 64)
		all = append(all, procInfo{pid: pid, parent: parent, cpuSeconds: parseCPUTime(fields[3]), rssBytes: rssKB * 1024})
	}
	return all, nil
}

// parseCPUTime parses the time column of ps: "[[days-]hours:]minutes:seconds",
// where seconds may have a fraction.
func parseCPUTime(text string) float64 {
	days := 0.0
	if day, rest, found := strings.Cut(text, "-"); found {
		days, _ = strconv.ParseFloat(day, 64)
		text = rest
	}
	seconds := 0.0
	for _, part := range strings.Split(text, ":") {
		value, _ := strconv.ParseFloat(part, 64)
		seconds = seconds*60 + value
	}
	return days*86400 + seconds
}
