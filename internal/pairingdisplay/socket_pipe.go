// Pure naming and access-rule helpers for the Windows pull-command pipe
// (socket_windows.go). Kept free of build tags so the rules are unit-tested
// on every CI host, not only on a Windows box.
package pairingdisplay

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"
)

// pipePrefix is the Windows named pipe's name before the state-dir digest.
const pipePrefix = `\\.\pipe\citadel-pairing-`

// pipeNameForStateDir derives the pull-command pipe name from the node
// config dir, so the worker and `citadel pairing-code` agree on it the same
// way they agree on <stateDir>/pairing.sock on POSIX. Windows paths are case
// insensitive, so the cleaned path is folded to lower case before hashing.
// Returns "" for an empty stateDir.
func pipeNameForStateDir(stateDir string) string {
	if stateDir == "" {
		return ""
	}
	key := strings.ToLower(filepath.Clean(stateDir))
	sum := sha256.Sum256([]byte(key))
	return pipePrefix + hex.EncodeToString(sum[:16])
}

// pipeSDDL is the pipe's security descriptor: a protected DACL (no
// inherited entries) granting access only to ownerSID, the account the
// worker runs as, and to the built-in Administrators group. Everyone else,
// including other standard users, is denied by the kernel at open time.
// Note that the Administrators entry only matches an ELEVATED token: a
// non-elevated administrator other than the owner is refused (UAC filters
// the group to deny-only).
func pipeSDDL(ownerSID string) string {
	return "D:P(A;;GA;;;" + ownerSID + ")(A;;GA;;;BA)"
}

// localSystemSID is the well-known SID of the LocalSystem account, the
// account a Windows service install of the worker runs as.
const localSystemSID = "S-1-5-18"
const administratorsSID = "S-1-5-32-544"

// pipeServerAllowed decides whether the client may trust the process
// serving the pipe: it must run as the client's own account, as
// LocalSystem, or as the owner of the node config dir. Anything else is a
// different account that took the name first, so the client refuses
// rather than print its code.
func pipeServerAllowed(serverSID, clientSID, stateDirOwnerSID string) bool {
	if serverSID == "" {
		return false
	}
	return strings.EqualFold(serverSID, clientSID) ||
		strings.EqualFold(serverSID, localSystemSID) ||
		strings.EqualFold(serverSID, administratorsSID) ||
		(stateDirOwnerSID != "" && strings.EqualFold(serverSID, stateDirOwnerSID))
}
