//go:build !linux && !darwin

package doctext

// applyHardMemoryLimit is a no-op here. On Windows the parent confines the
// child in a job object with a per-process memory limit (proc_windows.go); on
// other systems only the heap guard and the deadline apply.
func applyHardMemoryLimit(limit uint64) {}
