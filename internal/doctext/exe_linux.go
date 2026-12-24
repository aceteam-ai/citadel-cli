//go:build linux

package doctext

import "os"

// selfExe names the running image. /proc/self/exe keeps working after an update
// replaces the binary on disk, so the child is always the same build as the
// worker (a replaced path could hold an older binary without the child entry).
func selfExe() (string, error) {
	const p = "/proc/self/exe"
	if _, err := os.Stat(p); err == nil {
		return p, nil
	}
	return os.Executable()
}
