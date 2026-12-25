//go:build !windows

package service

// MachineServiceActive is Windows only: elsewhere the per-user background
// worker does not exist beside a machine-wide service.
func MachineServiceActive() (bool, error) { return false, nil }
