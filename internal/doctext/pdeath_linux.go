//go:build linux

package doctext

import "syscall"

// setParentDeathSignal makes the kernel kill the child if the worker dies.
func setParentDeathSignal(attr *syscall.SysProcAttr) { attr.Pdeathsig = syscall.SIGKILL }
