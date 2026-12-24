// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package supervisor starts and stops the processes the gateway manages:
// workers, servers, commands and the prepare step. Each one runs in its own
// process group, so that signals reach what it started too.
package supervisor

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Spec describes a process to start.
type Spec struct {
	// Argv is the executable and its arguments. The executable is looked up
	// in the PATH of Env, not in the gateway's own.
	Argv []string
	// Env is the whole environment, as "NAME=value".
	Env []string
	Dir string
	// ExtraFiles become file descriptors 3, 4, ... of the process.
	ExtraFiles []*os.File
	// Stdout and Stderr default to those of the gateway.
	Stdout, Stderr io.Writer
}

// Process is a started process.
type Process struct {
	cmd  *exec.Cmd
	done chan struct{}

	mu       sync.Mutex
	exitCode int
	waitErr  error
}

// Start starts the process in a new process group.
func Start(spec Spec) (*Process, error) {
	if len(spec.Argv) == 0 {
		return nil, errors.New("no command")
	}
	executable, err := LookPath(spec.Argv[0], spec.Env)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(executable, spec.Argv[1:]...)
	cmd.Args[0] = spec.Argv[0]
	cmd.Env = spec.Env
	cmd.Dir = spec.Dir
	cmd.ExtraFiles = spec.ExtraFiles
	cmd.Stdout, cmd.Stderr = spec.Stdout, spec.Stderr
	if cmd.Stdout == nil {
		cmd.Stdout = os.Stdout
	}
	if cmd.Stderr == nil {
		cmd.Stderr = os.Stderr
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// The process is recorded as ours before the reaper of orphans can look
	// at it: a child that exits at once must still be left to its owner.
	reaping.RLock()
	err = cmd.Start()
	if err == nil {
		started.Store(cmd.Process.Pid, struct{}{})
	}
	reaping.RUnlock()
	if err != nil {
		return nil, err
	}
	p := &Process{cmd: cmd, done: make(chan struct{})}
	pid := cmd.Process.Pid
	go func() {
		err := cmd.Wait()
		started.Delete(pid)
		p.mu.Lock()
		p.exitCode, p.waitErr = exitCode(cmd, err)
		p.mu.Unlock()
		close(p.done)
	}()
	return p, nil
}

// started holds the pids of the processes this package started and has not
// collected yet.
var started sync.Map

// reaping orders the start of a process, which takes it for reading, and a
// pass of the reaper of orphans, which takes it for writing.
var reaping sync.RWMutex

func isStarted(pid int) bool {
	_, found := started.Load(pid)
	return found
}

// exitCode maps the end of a process to a shell-style status: its own exit
// code, or 128 plus the number of the signal that killed it.
func exitCode(cmd *exec.Cmd, waitErr error) (int, error) {
	if waitErr == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal()), nil
		}
		return exitErr.ExitCode(), nil
	}
	return -1, waitErr
}

// Pid is the process id, which is also the id of its process group.
func (p *Process) Pid() int { return p.cmd.Process.Pid }

// Done is closed when the process has exited.
func (p *Process) Done() <-chan struct{} { return p.done }

// ExitCode is the status of the process once Done is closed: its exit code,
// or 128 plus the signal that killed it. err is a failure to wait for it.
func (p *Process) ExitCode() (code int, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exitCode, p.waitErr
}

// Signal sends a signal to the process group.
func (p *Process) Signal(sig syscall.Signal) {
	syscall.Kill(-p.cmd.Process.Pid, sig) // nolint: errcheck
}

// Stop asks the process group to terminate, waits for the process up to
// grace, then kills the group. It returns when the process has exited. A
// process that has exited already may have left others in its group, which
// are killed too.
func (p *Process) Stop(grace time.Duration) {
	select {
	case <-p.done:
		p.Signal(syscall.SIGKILL)
		return
	default:
	}
	p.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(grace):
		p.Signal(syscall.SIGKILL)
		<-p.done
	}
	// whatever the process left behind in its group
	p.Signal(syscall.SIGKILL)
}

// LookPath finds an executable as a shell would with the PATH of env.
func LookPath(name string, env []string) (string, error) {
	if strings.ContainsRune(name, filepath.Separator) {
		return name, nil
	}
	path := os.Getenv("PATH")
	for _, entry := range env {
		if value, found := strings.CutPrefix(entry, "PATH="); found {
			path = value
		}
	}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			dir = "."
		}
		candidate := filepath.Join(dir, name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("executable %q not found in PATH", name)
}

// SetEnv returns env with name set to value, replacing an earlier setting.
func SetEnv(env []string, name, value string) []string {
	prefix := name + "="
	result := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if !strings.HasPrefix(entry, prefix) {
			result = append(result, entry)
		}
	}
	return append(result, prefix+value)
}

// GetEnv returns the value of name in env.
func GetEnv(env []string, name string) string {
	prefix := name + "="
	value := ""
	for _, entry := range env {
		if rest, found := strings.CutPrefix(entry, prefix); found {
			value = rest
		}
	}
	return value
}

// Backoff gives the delays between restarts: 1 s, doubling up to 30 s.
type Backoff struct {
	failures int
}

// Next returns the delay before the next restart and counts a failure.
func (b *Backoff) Next() time.Duration {
	delay := time.Second << min(b.failures, 5)
	b.failures++
	return min(delay, 30*time.Second)
}

// Failures is the number of consecutive failures.
func (b *Backoff) Failures() int { return b.failures }

// Reset forgets the failures, after the process proved healthy.
func (b *Backoff) Reset() { b.failures = 0 }
