//go:build unix && !linux

package acpsession

import "syscall"

// procAttr puts the child in its own process group. There is no parent-death
// signal on this platform.
func procAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setpgid: true} }
