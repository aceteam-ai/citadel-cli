//go:build !windows

package service

// RunAsWindowsService reports handled=false: only Windows has a Service
// Control Manager.
func RunAsWindowsService(func() int) (handled bool, exitCode int) { return false, 0 }
