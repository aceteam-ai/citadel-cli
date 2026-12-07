//go:build windows

package lanerun

import "os"

func linkCount(os.FileInfo) uint64 { return 1 }

func trustedOwner(os.FileInfo) bool { return false }

func userOwner(os.FileInfo) bool { return false }
