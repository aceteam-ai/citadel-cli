//go:build windows

package laneenroll

import "os"

// ownedPrivate has no uid or meaningful mode bits to judge on Windows; the
// node directory's ACL is the boundary there.
func ownedPrivate(os.FileInfo) bool { return true }
