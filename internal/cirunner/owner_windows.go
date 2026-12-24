//go:build windows

package cirunner

import "os"

func ownedByRoot(os.FileInfo) bool { return false }
