// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package supervisor

import (
	"os"
	"os/signal"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// BecomeSubreaper makes the gateway the parent of the orphans of its children
// and collects them when they exit, so that no zombie is left when the
// gateway is the main process of a container.
//
// Processes the gateway started itself are waited for by their owners. The
// loop therefore looks at an exited child without collecting it, and collects
// it only when it is not one of those.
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

func reapOrphans() {
	for {
		var info unix.Siginfo
		if err := unix.Waitid(unix.P_ALL, 0, &info, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT, nil); err != nil {
			return
		}
		pid := siginfoPid(&info)
		if pid == 0 || isStarted(pid) {
			return // nothing exited, or one of ours: its owner collects it
		}
		var status syscall.WaitStatus
		if _, err := syscall.Wait4(pid, &status, syscall.WNOHANG, nil); err != nil {
			return
		}
	}
}

// siginfoPid reads si_pid of a SIGCHLD siginfo: it follows si_signo, si_errno
// and si_code, three 32-bit integers, aligned to the size of a pointer.
func siginfoPid(info *unix.Siginfo) int {
	offset := uintptr(12)
	if unsafe.Sizeof(uintptr(0)) == 8 {
		offset = 16
	}
	return int(*(*int32)(unsafe.Add(unsafe.Pointer(info), offset)))
}
