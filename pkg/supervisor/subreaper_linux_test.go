// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package supervisor

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// zombies returns the exited, uncollected children of this process.
func zombies(t *testing.T) []int {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	var found []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		if parent, zombie := processState(pid); zombie && parent == os.Getpid() {
			found = append(found, pid)
		}
	}
	return found
}

func TestSubreaper(t *testing.T) {
	if err := BecomeSubreaper(); err != nil {
		t.Skipf("cannot become a child subreaper here: %v", err)
	}

	// Children that exit at once, started from several goroutines while
	// orphans come and go: each one must keep its own exit code.
	t.Run("own children keep their exit codes", func(t *testing.T) {
		stop := make(chan struct{})
		var noise sync.WaitGroup
		noise.Add(1)
		go func() {
			defer noise.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				// the shell exits at once and leaves an orphan that exits just after
				process, err := Start(Spec{Argv: []string{"/bin/sh", "-c", "(sleep 0.01) & exit 0"}, Env: os.Environ()})
				if err == nil {
					<-process.Done()
				}
			}
		}()
		var wg sync.WaitGroup
		failures := make(chan string, 64)
		for worker := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for round := range 150 {
					expected := (worker*31 + round) % 200
					process, err := Start(Spec{Argv: []string{"/bin/sh", "-c", "exit " + strconv.Itoa(expected)}, Env: os.Environ()})
					if err != nil {
						failures <- err.Error()
						return
					}
					<-process.Done()
					if code, err := process.ExitCode(); err != nil || code != expected {
						failures <- "expected exit code " + strconv.Itoa(expected) + ", got " + strconv.Itoa(code) + ", error " + errorText(err)
						return
					}
				}
			}()
		}
		wg.Wait()
		close(stop)
		noise.Wait()
		close(failures)
		for failure := range failures {
			t.Error(failure)
		}
	})

	// Many orphans that exit together: one pass must take them all.
	t.Run("orphans are collected", func(t *testing.T) {
		pids := filepath.Join(t.TempDir(), "pids")
		script := `for i in $(seq 1 30); do (sleep 0.3) & echo $! >> "` + pids + `"; done; exit 0`
		process, err := Start(Spec{Argv: []string{"/bin/sh", "-c", script}, Env: os.Environ()})
		if err != nil {
			t.Fatal(err)
		}
		<-process.Done()
		recorded, err := os.ReadFile(pids)
		if err != nil {
			t.Fatal(err)
		}
		orphans := strings.Fields(string(recorded))
		if len(orphans) != 30 {
			t.Fatalf("Expected 30 orphans, the script started %d", len(orphans))
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			left := 0
			for _, pid := range orphans {
				if _, err := os.Stat("/proc/" + pid); err == nil {
					left++
				}
			}
			if left == 0 && len(zombies(t)) == 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%d of the orphans are still there, zombies: %v", left, zombies(t))
			}
			time.Sleep(50 * time.Millisecond)
		}
	})
}

func errorText(err error) string {
	if err == nil {
		return "none"
	}
	return err.Error()
}
