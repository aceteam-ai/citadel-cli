//go:build linux || darwin

package housekeeping

import (
	"os"
	"syscall"
)

// Different devices are definite evidence of a nested filesystem. Matching
// device numbers cannot rule out bind mounts on the same filesystem.
func sameFilesystem(a, b os.FileInfo) bool {
	left, ok := a.Sys().(*syscall.Stat_t)
	if !ok || left == nil {
		return false
	}
	right, ok := b.Sys().(*syscall.Stat_t)
	return ok && right != nil && left.Dev == right.Dev
}
