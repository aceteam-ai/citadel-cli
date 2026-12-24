//go:build !unix

package heavyslot

import "os"

const peakMemorySource = ""

func peakMemoryMB(*os.ProcessState) (uint64, bool) { return 0, false }

func exitCode(state *os.ProcessState, waitErr error) int {
	if state == nil {
		if waitErr != nil {
			return 1
		}
		return 0
	}
	return state.ExitCode()
}
