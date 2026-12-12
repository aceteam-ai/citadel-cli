//go:build linux || darwin

package doctext

import "syscall"

// applyHardMemoryLimit caps the child's data segment. On Linux (4.7 and later)
// RLIMIT_DATA counts private writable mappings, which is where the Go heap
// lives, so an allocation past it fails and the runtime aborts the child. On
// macOS the limit is best effort: the kernel may not enforce it, and the heap
// guard in startMemoryGuard is the only ceiling there. Errors are ignored for
// the same reason.
func applyHardMemoryLimit(limit uint64) {
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_DATA, &rl); err != nil {
		return
	}
	if uint64(rl.Max) < limit {
		limit = uint64(rl.Max)
	}
	rl.Cur = limit
	_ = syscall.Setrlimit(syscall.RLIMIT_DATA, &rl)
}
