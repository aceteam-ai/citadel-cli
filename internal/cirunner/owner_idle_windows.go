//go:build windows

package cirunner

import (
	"errors"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32               = windows.NewLazySystemDLL("user32.dll")
	procGetLastInputInfo = user32.NewProc("GetLastInputInfo")
	kernel32             = windows.NewLazySystemDLL("kernel32.dll")
	procGetTickCount     = kernel32.NewProc("GetTickCount")
)

// lastInputInfo is LASTINPUTINFO.
type lastInputInfo struct {
	cbSize uint32
	dwTime uint32
}

// OwnerIdleReader returns the desktop input-idle reader for the owner_active
// guard: the time since the last keyboard or mouse input in this process's
// session. A process in session 0 (a service) sees no desktop, so its reading
// is an error, never "idle".
func OwnerIdleReader() func() (time.Duration, error) {
	return readOwnerIdle
}

func readOwnerIdle() (time.Duration, error) {
	var session uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session); err != nil {
		return 0, err
	}
	return ownerIdleFrom(session, func() (uint32, uint32, error) {
		info := lastInputInfo{cbSize: uint32(unsafe.Sizeof(lastInputInfo{}))}
		if r, _, err := procGetLastInputInfo.Call(uintptr(unsafe.Pointer(&info))); r == 0 {
			return 0, 0, err
		}
		now, _, _ := procGetTickCount.Call()
		return uint32(now), info.dwTime, nil
	})
}

// ownerIdleFrom is the testable half: both tick counts are the 32-bit
// millisecond counter, so the subtraction wraps correctly after 49 days.
func ownerIdleFrom(session uint32, ticks func() (now, last uint32, err error)) (time.Duration, error) {
	if session == 0 {
		return 0, errors.New("no interactive desktop in session 0")
	}
	now, last, err := ticks()
	if err != nil {
		return 0, err
	}
	return time.Duration(now-last) * time.Millisecond, nil
}
