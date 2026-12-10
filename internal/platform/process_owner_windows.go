//go:build windows

// internal/platform/process_owner_windows.go
//
// Windows owner identity through the process creation time. Access denied,
// a missing start time and an exited process all fail closed, unlike
// processAliveWithStart which errs toward alive for the orphan sweeps.
package platform

import (
	"errors"

	"golang.org/x/sys/windows"
)

func processOwnerIdentity(pid int) (int64, bool, error) {
	if pid <= 0 {
		return 0, false, errors.New("bad pid")
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return 0, false, err
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return 0, false, err
	}
	if code != stillActive {
		return 0, false, nil
	}
	start, err := processStartToken(h)
	if err != nil {
		return 0, false, err
	}
	if start == 0 {
		return 0, false, errors.New("no start token")
	}
	return start, true, nil
}

func processIdentityToken() int64 {
	return currentProcessStartToken()
}
