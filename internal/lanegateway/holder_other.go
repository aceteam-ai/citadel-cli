//go:build !linux && !windows

package lanegateway

import "os"

func defaultHolderIDs() ([]int, error) { return []int{os.Getuid(), os.Geteuid()}, nil }

// HardenMemory is a no-op where prctl does not exist.
func HardenMemory() error { return nil }
