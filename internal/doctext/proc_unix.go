//go:build !windows

package doctext

import (
	"os/exec"
	"syscall"
)

// startChild starts cmd as the leader of its own process group, so kill ends
// the child and anything it spawned (and, on Linux, the child dies with the
// worker). release is a no-op here.
func startChild(cmd *exec.Cmd) (kill func(), release func(), err error) {
	attr := &syscall.SysProcAttr{Setpgid: true}
	setParentDeathSignal(attr)
	cmd.SysProcAttr = attr
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	pid := cmd.Process.Pid
	kill = func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = cmd.Process.Kill()
	}
	return kill, func() {}, nil
}
