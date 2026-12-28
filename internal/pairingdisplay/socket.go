// The pull-command socket (citadel #659 P1, design doc §9.2/§14).
//
// The console renderer (render_linux.go) only reaches a genuinely-headed
// node -- the realistic majority of the fleet is headless GPU servers with
// no VT to write to at all. For those, `citadel pairing-code` is the
// answer: a short-lived CLI invocation, run by a human with their OWN
// independent shell access (SSH key, physical login), that reads back
// whatever code the long-running `citadel work`/control-center process is
// currently holding.
//
// # Why a socket, and not the crash marker or the status HTTP server
//
// The pending code lives in the MEMORY of the long-running worker process
// (Manager.pending); `citadel pairing-code` is a SEPARATE, short-lived
// process, so a cross-process transport is required. The design doc (§9.2)
// checked the two existing candidates and rejected both: the worker's
// status HTTP server is unauthenticated locally and, under --gateway, is
// additionally served over the mesh VPN listener -- the code must never
// ride it in any field; and internal/instance's socket is a raw PTY attach
// relay for the TUI, wrong protocol and wrong directory. This is therefore
// a dedicated, purpose-built Unix socket.
//
// # One access boundary per platform
//
// On POSIX (socket_posix.go, `//go:build !windows`) the socket file's
// `0600` permission bit is the ONLY access control: only the same UID (or
// root) can connect, enforced by the kernel on Linux and macOS. That does
// NOT carry over to Windows: Go's `os.Chmod` there only toggles the
// read-only attribute and sets no DACL. So Windows (socket_windows.go,
// citadel #962) serves the same one-shot protocol over a named pipe whose
// protected DACL grants only the worker's account and elevated
// Administrators, rejects remote clients, refuses to share a name another
// account already holds, and is dialed at the Identification
// impersonation level by a client that verifies the serving account. See
// socket_windows.go's doc comment for the full rule.
//
// # Shape of the mechanism (POSIX; Windows differs only as noted above)
//
//   - Path: <stateDir>/pairing.sock, where stateDir is the SAME
//     network.GetNodeConfigDir() Configure() is pointed at -- the
//     machine-convergent node config dir (the #383/#845 rule this whole
//     package already follows for the crash marker), so a root `citadel
//     work` and a non-root operator's `citadel pairing-code` invocation
//     resolve the identical path.
//   - Mode 0600, enforced by the kernel on POSIX -- see above.
//   - Listener lifetime is tied to a pending code, not the process: it
//     starts on a successful Show (regardless of console-render outcome --
//     see manager.go's Show) and stops the moment nothing is pending
//     (Clear, TTL expiry, replacement, or graceful Shutdown), all via
//     startSocketLocked/stopSocketLocked from within clearPendingLocked.
//     There is nothing to serve outside that window, so there is no
//     listening socket outside it either.
//   - Protocol: one-shot, unauthenticated-at-the-application-layer
//     request/response. A client connects and reads until EOF; the server
//     writes one JSON PendingCodeInfo and closes. There is no request to
//     parse: the endpoint's own access boundary (file mode on POSIX, DACL
//     on Windows) is the only access control this needs (mirrors the
//     design doc's explicit call-out that the TTY check on the CLI side is
//     "cosmetic", not load-bearing).
package pairingdisplay

import (
	"time"
)

// socketFileName is the pull-command socket's filename, written under the
// same machine-convergent state dir as stateMarkerFile. Never contains the
// code on disk: on POSIX it is a Unix socket special file, not a regular
// file with content; it is never created at all on Windows, which uses a
// named pipe (pipeNameForStateDir) instead.
const socketFileName = "pairing.sock"

// PendingCodeInfo is what the pull-command endpoint serves to
// `citadel pairing-code` (cmd/pairing_code.go). Code is the one sensitive
// field (see the package doc's no-leak discipline): it must never be
// logged or written to the crash marker, only served over the 0600 socket
// (POSIX) or the owner-and-Administrators pipe (Windows).
type PendingCodeInfo struct {
	// Pending is false when nothing is currently pending (including "no
	// worker process is running at all"; see RequestPendingCode).
	Pending        bool      `json:"pending"`
	Code           string    `json:"code,omitempty"`
	GrantRequestID string    `json:"grant_request_id,omitempty"`
	RequestedBy    string    `json:"requested_by,omitempty"`
	ExpiresAt      time.Time `json:"expires_at,omitempty"`
	TTLSeconds     int       `json:"ttl_seconds,omitempty"`
}
