//go:build !windows

package testrun

import (
	"os/exec"
	"syscall"
)

// prepareCapped starts the command as the leader of its own process group, so
// the niceness covers every process the command forks and a timeout kills the
// whole group rather than only the leader.
func prepareCapped(cmd *exec.Cmd, _ int) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

// applyNice lowers the priority of the command's process group. Processes
// forked afterwards inherit it. Best effort: a failure leaves the command at
// the caller's priority but still under the slot limit.
func applyNice(cmd *exec.Cmd, nice int) {
	if nice <= 0 || cmd.Process == nil {
		return
	}
	_ = syscall.Setpriority(syscall.PRIO_PGRP, cmd.Process.Pid, nice)
}
