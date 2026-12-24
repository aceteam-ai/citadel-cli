//go:build !linux && !windows

package doctext

import "syscall"

func setParentDeathSignal(*syscall.SysProcAttr) {}
