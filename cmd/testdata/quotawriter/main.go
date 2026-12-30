//go:build linux

// Command quotawriter is the workload of the workspace disk quota runtime test.
// It runs as the workspace tenant: it tries to leave the capped quota project,
// then writes until the volume refuses more.
package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"syscall"
	"unsafe"
)

const (
	fsGetXattr   = 0x801c581f
	fsSetXattr   = 0x401c5820
	fsSetFlags   = 0x40086602
	fs32SetFlags = 0x40046602
)

type fsxattr struct {
	Flags, ExtSize, NextEnts, ProjectID, CowExtSize uint32
	_                                               [8]byte
}

func ioctl(f *os.File, command uintptr, arg unsafe.Pointer) syscall.Errno {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), command, uintptr(arg))
	return errno
}

func fail(format string, args ...any) {
	fmt.Printf("FAIL: "+format+"\n", args...)
	os.Exit(1)
}

func main() {
	limit, err := strconv.ParseInt(os.Args[1], 10, 64)
	if err != nil {
		fail("limit: %v", err)
	}
	if err := os.Mkdir("/workspace/data", 0o700); err != nil {
		fail("mkdir: %v", err)
	}
	dir, err := os.Open("/workspace/data")
	if err != nil {
		fail("open: %v", err)
	}
	var attr fsxattr
	if errno := ioctl(dir, fsGetXattr, unsafe.Pointer(&attr)); errno != 0 || attr.ProjectID == 0 {
		fail("volume has no quota project: project=%d errno=%v", attr.ProjectID, errno)
	}
	fmt.Printf("project %d\n", attr.ProjectID)

	escape := attr
	escape.ProjectID = 0
	var flags uint64
	for _, tc := range []struct {
		name    string
		command uintptr
		arg     unsafe.Pointer
	}{
		{"FSSETXATTR", fsSetXattr, unsafe.Pointer(&escape)},
		// The kernel reads 32 bits of the command; a filter that compares 64 is bypassed.
		{"FSSETXATTR with a high bit", fsSetXattr | 1<<32, unsafe.Pointer(&escape)},
		{"SETFLAGS", fsSetFlags, unsafe.Pointer(&flags)},
		{"32-bit SETFLAGS", fs32SetFlags, unsafe.Pointer(&flags)},
	} {
		if errno := ioctl(dir, tc.command, tc.arg); errno != syscall.EPERM {
			fail("%s was not refused by the filter: errno=%d", tc.name, errno)
		}
	}
	fmt.Println("project escape refused")

	out, err := os.Create("/workspace/data/fill")
	if err != nil {
		fail("create: %v", err)
	}
	block := make([]byte, 1<<20)
	var written int64
	for written < 2*limit {
		n, err := out.Write(block)
		written += int64(n)
		if err == nil && written%(64<<20) == 0 {
			err = out.Sync()
		}
		if err == nil {
			continue
		}
		if !errors.Is(err, syscall.ENOSPC) && !errors.Is(err, syscall.EDQUOT) {
			fail("unexpected write error: %v", err)
		}
		if written > limit || written < limit/2 {
			fail("write stopped at %d bytes, limit %d", written, limit)
		}
		fmt.Printf("write refused at %d bytes: %v\n", written, err)
		return
	}
	fail("wrote %d bytes past the %d byte limit", written, limit)
}
