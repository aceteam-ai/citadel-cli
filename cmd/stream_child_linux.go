//go:build linux

package cmd

import "syscall"

// streamChildAttr asks the kernel to stop the stream host if the worker that
// started it dies, so a crashed worker never leaves an unsupervised host.
func streamChildAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
}
