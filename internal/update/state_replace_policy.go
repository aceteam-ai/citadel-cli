package update

import (
	"fmt"
	"time"
)

// stateReplaceDelays bounds how long a writer retries a replacement that a
// transient open handle refused (an antivirus scan, or a reader from an older
// binary that opened state.json without FILE_SHARE_DELETE). It runs under the
// state lock, so the total stays well below stateLockTimeout.
var stateReplaceDelays = []time.Duration{
	10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond,
	80 * time.Millisecond, 160 * time.Millisecond, 250 * time.Millisecond,
	250 * time.Millisecond, 250 * time.Millisecond,
}

// retryStateReplace runs replace once, then once more after each delay while
// the error is retryable. The last error is returned unchanged.
func retryStateReplace(replace func() error, retryable func(error) bool, delays []time.Duration, sleep func(time.Duration)) error {
	err := replace()
	for _, delay := range delays {
		if err == nil || !retryable(err) {
			return err
		}
		sleep(delay)
		err = replace()
	}
	return err
}

// windowsAdministratorsSID is BUILTIN\Administrators. An elevated token
// usually makes it the default owner of the files it creates.
const windowsAdministratorsSID = "S-1-5-32-544"

// stateOwnerReplacementAllowed decides whether a Windows state replacement may
// be published with a different owner than the file it replaces. Only the same
// account seen through a different elevation is accepted: both owners must be
// the current token user or BUILTIN\Administrators, and the token must carry
// the Administrators group. A service account cannot take over an admin state.
func stateOwnerReplacementAllowed(existing, replacement, tokenUser string, tokenIsAdmin bool) bool {
	if existing == "" || replacement == "" {
		return false
	}
	if existing == replacement {
		return true
	}
	if tokenUser == "" || tokenUser == "S-1-5-18" || !tokenIsAdmin {
		return false
	}
	sameAccount := func(sid string) bool { return sid == tokenUser || sid == windowsAdministratorsSID }
	return sameAccount(existing) && sameAccount(replacement)
}

func stateOwnerError(existing, replacement string) error {
	return fmt.Errorf("update state owner %s cannot be kept: the replacement is owned by %s and its owner could not be changed", existing, replacement)
}
