//go:build linux

package cirunner

import "syscall"

func hookFactsNonblockFlag() int { return syscall.O_NONBLOCK }
