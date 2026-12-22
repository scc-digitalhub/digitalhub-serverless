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

// procStats sums the CPU time and resident memory of a process group.
type procStats struct {
	cpuSeconds float64
	rssBytes   int64
	processes  int
}

// groupStats reads /proc where there is one (Linux), and asks ps elsewhere.
func groupStats(pgid int) (procStats, error) {
	if _, err := os.Stat("/proc/self/stat"); err == nil {
		return groupStatsProc(pgid)
	}
	return groupStatsPs(pgid)
}

// linuxClockTicks is USER_HZ, which is 100 on every Linux architecture Go supports.
const linuxClockTicks = 100

func groupStatsProc(pgid int) (procStats, error) {
	var stats procStats
	entries, err := filepath.Glob("/proc/[0-9]*/stat")
	if err != nil {
		return stats, err
	}
	for _, entry := range entries {
		data, err := os.ReadFile(entry)
		if err != nil {
			continue // the process ended
		}
		// the command, in parentheses, may contain spaces: fields follow the last ")"
		text := string(data)
		end := strings.LastIndex(text, ")")
		if end < 0 {
			continue
		}
		fields := strings.Fields(text[end+1:])
		// fields[0] is field 3 (state) of proc(5): pgrp is 5, utime 14, stime 15, rss 24
		if len(fields) < 22 {
			continue
		}
		if group, _ := strconv.Atoi(fields[2]); group != pgid {
			continue
		}
		utime, _ := strconv.ParseFloat(fields[11], 64)
		stime, _ := strconv.ParseFloat(fields[12], 64)
		rssPages, _ := strconv.ParseInt(fields[21], 10, 64)
		stats.cpuSeconds += (utime + stime) / linuxClockTicks
		stats.rssBytes += rssPages * int64(os.Getpagesize())
		stats.processes++
	}
	if stats.processes == 0 {
		return stats, fmt.Errorf("no process in group %d", pgid)
	}
	return stats, nil
}

func groupStatsPs(pgid int) (procStats, error) {
	var stats procStats
	out, err := exec.Command("ps", "-A", "-o", "pgid=,rss=,time=").Output()
	if err != nil {
		return stats, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		if group, _ := strconv.Atoi(fields[0]); group != pgid {
			continue
		}
		rssKB, _ := strconv.ParseInt(fields[1], 10, 64)
		stats.rssBytes += rssKB * 1024
		stats.cpuSeconds += parseCPUTime(fields[2])
		stats.processes++
	}
	if stats.processes == 0 {
		return stats, fmt.Errorf("no process in group %d", pgid)
	}
	return stats, nil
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
