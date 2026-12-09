// internal/platform/process_owner.go
//
// Strict owner identity for a setup handoff (citadel-cli#2162). The orphan
// sweeps use sessionOwnerAlive, which errs toward "alive" so they never delete
// a live session's files on doubt. A handoff is the opposite decision: handing
// a setup server to the wrong local process is worse than opening the browser
// fallback, so this check fails closed.
package platform

// ProcessOwnerVerified reports whether pid is the live, non-zombie process
// whose identity token is startToken. A non-positive pid or start token, an
// unreadable identity (including access denied) and a zombie all report false.
func ProcessOwnerVerified(pid int, startToken int64) bool {
	if pid <= 0 || startToken <= 0 {
		return false
	}
	got, alive, err := processOwnerIdentity(pid)
	return err == nil && alive && got == startToken
}

// ProcessIdentityToken returns this process's identity token, or 0 when the
// platform cannot read it. A token file carrying 0 never verifies.
func ProcessIdentityToken() int64 {
	return processIdentityToken()
}
