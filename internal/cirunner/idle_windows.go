//go:build windows

package cirunner

import (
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

// lastInputInfo is the Win32 LASTINPUTINFO structure.
type lastInputInfo struct {
	cbSize uint32
	dwTime uint32
}

// UserIdle reports how long the interactive desktop has had no keyboard or
// mouse input. It reads only the elapsed time, never what the input was. A
// process in session 0 (a service) sees no user input at all, so it reports
// no reading rather than an always-idle desktop.
func UserIdle() (time.Duration, bool) {
	var session uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session); err != nil || session == 0 {
		return 0, false
	}
	if procGetLastInputInfo.Find() != nil || procGetTickCount.Find() != nil {
		return 0, false
	}
	info := lastInputInfo{cbSize: uint32(unsafe.Sizeof(lastInputInfo{}))}
	r, _, _ := procGetLastInputInfo.Call(uintptr(unsafe.Pointer(&info)))
	if r == 0 {
		return 0, false
	}
	// dwTime is a GetTickCount value, so compare it with the same counter.
	now, _, _ := procGetTickCount.Call()
	return tickIdle(uint32(now), info.dwTime), true
}
