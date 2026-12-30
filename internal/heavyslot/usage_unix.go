//go:build unix

package heavyslot

import (
	"os"
	"runtime"
	"syscall"
)

// peakMemorySource names the measurement: the kernel's peak resident set of
// the command, the largest of the process and the descendants it waited for.
const peakMemorySource = "rusage_maxrss"

func peakMemoryMB(state *os.ProcessState) (uint64, bool) {
	if state == nil {
		return 0, false
	}
	usage, ok := state.SysUsage().(*syscall.Rusage)
	if !ok || usage == nil || usage.Maxrss <= 0 {
		return 0, false
	}
	bytes := uint64(usage.Maxrss)
	if runtime.GOOS != "darwin" {
		// Linux and the BSDs report kilobytes; macOS reports bytes.
		bytes *= 1024
	}
	return (bytes + (1<<20 - 1)) >> 20, true
}

func exitCode(state *os.ProcessState, waitErr error) int {
	if state == nil {
		if waitErr != nil {
			return 1
		}
		return 0
	}
	if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return state.ExitCode()
}
