//go:build !linux

package cmd

import "syscall"

// Without a parent-death signal the supervised host watches its parent PID
// instead (see watchStreamParent).
func streamChildAttr() *syscall.SysProcAttr { return nil }
