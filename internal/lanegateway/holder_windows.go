//go:build windows

package lanegateway

// HardenMemory is a no-op on Windows; lane runs do not start there.
func HardenMemory() error { return nil }
