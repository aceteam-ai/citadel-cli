//go:build darwin

// internal/platform/process_owner_darwin.go
//
// macOS owner identity through sysctl. Missing or unreadable start times fail
// closed, unlike sessionOwnerAlive which errs toward alive.
package platform

import "errors"

func processOwnerIdentity(pid int) (int64, bool, error) {
	if pid <= 0 {
		return 0, false, errors.New("bad pid")
	}
	start, err := processStartToken(pid)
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
