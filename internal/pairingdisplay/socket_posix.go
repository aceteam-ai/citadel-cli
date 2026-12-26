//go:build !windows

// The pull-command socket's POSIX implementation (citadel #659 P1). Built
// on every non-Windows platform (Linux, macOS, and other Unix targets this
// module might someday build for). Windows uses a named pipe with an
// explicit DACL instead (socket_windows.go); see socket.go's package doc.
package pairingdisplay

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

func (m *Manager) socketPath() string {
	if m.stateDir == "" {
		return ""
	}
	return filepath.Join(m.stateDir, socketFileName)
}

// startSocketLocked begins serving the pull-command socket for the
// currently-pending code. Called under m.mu, from Show, unconditionally
// (before any console-rendering attempt); see Show's doc comment. A
// failure here (no state dir configured, e.g. most tests; a permission
// error) is logged and never affects the console-delivery ShowOutcome:
// the pull command is an additional retrieval path, not the primary one.
func (m *Manager) startSocketLocked() {
	path := m.socketPath()
	if path == "" {
		return // no state dir configured; pull-command unavailable
	}
	// Best-effort: clear a stale socket file a crashed process left behind.
	// A live listener never leaves one (stopSocketLocked always removes its
	// own), so this only ever fires after a SIGKILL/crash, mirroring
	// ReconcileStale's crash-marker cleanup for the console leg.
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		m.logf("pairing-display: pull-command socket unavailable: %v", err)
		return
	}
	// The 0600 permission bit is the ACTUAL access-control boundary on
	// POSIX (kernel-enforced: only this UID or root can connect); see
	// socket.go's package doc. This is deliberately POSIX-only code: the
	// same call on Windows only toggles the read-only attribute, which is
	// why socket_windows.go sets a DACL on a named pipe instead.
	if err := os.Chmod(path, 0o600); err != nil {
		m.logf("pairing-display: failed to set pull-command socket permissions: %v", err)
		_ = ln.Close()
		_ = os.Remove(path)
		return
	}
	m.listener = ln
	go m.serveSocket(ln)
}

// stopSocketLocked closes the pull-command socket, if one is currently
// listening, and removes its file. Called under m.mu, from
// clearPendingLocked, so it runs on every path that clears m.pending
// (explicit Clear, TTL expiry, replacement, Shutdown).
func (m *Manager) stopSocketLocked() {
	if m.listener == nil {
		return
	}
	_ = m.listener.Close()
	m.listener = nil
	if path := m.socketPath(); path != "" {
		_ = os.Remove(path)
	}
}

// RequestPendingCode queries a locally-running citadel work/control-center
// process for its currently-pending pairing code, over the pull-command
// socket. stateDir MUST be network.GetNodeConfigDir(), the same
// machine-convergent directory Configure() is pointed at (this package
// stays a leaf and does not import internal/network itself; see Configure's
// doc comment for the identical convention).
//
// Returns (Pending: false, nil error), not an error, for every "there is
// nothing to retrieve" case: no code is currently pending, no worker
// process is running at all (ENOENT), or a stale socket file with nothing
// listening on it (ECONNREFUSED). A real dial/read/decode failure, or a
// permission error (the caller is not the socket owner and not root,
// still surfaced distinctly, since that IS actionable information, unlike
// the cases above), is returned as an error.
func RequestPendingCode(stateDir string, timeout time.Duration) (PendingCodeInfo, error) {
	var info PendingCodeInfo
	if stateDir == "" {
		return info, nil
	}
	path := filepath.Join(stateDir, socketFileName)

	conn, err := net.DialTimeout("unix", path, timeout)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
			return info, nil
		}
		if errors.Is(err, os.ErrPermission) {
			return info, fmt.Errorf("permission denied connecting to %s (are you the node's worker user, or root?): %w", path, err)
		}
		return info, fmt.Errorf("connect to pairing-code socket: %w", err)
	}
	defer conn.Close()
	return readPendingResponse(conn, timeout)
}
