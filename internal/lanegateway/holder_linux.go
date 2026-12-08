//go:build linux

package lanegateway

import "golang.org/x/sys/unix"

// defaultHolderIDs is the real, effective and saved uid of this process, the
// three the kernel consults before it lets another uid read the process's memory.
func defaultHolderIDs() ([]int, error) {
	r, e, s := unix.Getresuid()
	return []int{r, e, s}, nil
}

// HardenMemory marks this process non-dumpable, so even an identity that shares
// the uid cannot read it through /proc/<pid>/mem or ptrace. It is defense in
// depth: the identity rules above are what keep a different uid out.
func HardenMemory() error { return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0) }

// memoryHardened reports the current dumpable flag (test seam).
func memoryHardened() (bool, error) {
	v, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0)
	return v == 0, err
}
