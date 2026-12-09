//go:build linux

package laneop

import (
	"os"
	"strconv"
)

// NewIncumbentDead refuses to infer death from a tmux error or a transient
// proc read failure. Absence or a changed kernel start time is definitive.
func NewIncumbentDead() func(BoundIdentity) bool {
	return func(identity BoundIdentity) bool {
		if !panePIDExpr.MatchString(identity.HarnessPID) || !processStartPattern.MatchString(identity.HarnessStart) {
			return false
		}
		pid, err := strconv.Atoi(identity.HarnessPID)
		if err != nil {
			return false
		}
		if _, err := os.Stat("/proc/" + identity.HarnessPID); os.IsNotExist(err) {
			return true
		} else if err != nil {
			return false
		}
		current, ok := procIdentityAt(pid)
		return ok && current.start != identity.HarnessStart
	}
}
