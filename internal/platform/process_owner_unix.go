//go:build !windows && !darwin

// internal/platform/process_owner_unix.go
//
// Linux (and other Unix) owner identity through /proc. procIdentity is a
// package var so tests can inject a process table.
package platform

import "os"

func processOwnerIdentity(pid int) (int64, bool, error) {
	start, alive, err := procIdentity(pid)
	if err != nil || start == 0 {
		return 0, false, err
	}
	return int64(start), alive, nil
}

func processIdentityToken() int64 {
	start, alive, err := procIdentity(os.Getpid())
	if err != nil || !alive || start == 0 {
		return 0
	}
	return int64(start)
}
