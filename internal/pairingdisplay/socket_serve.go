// Transport-independent halves of the pull-command endpoint: the accept
// loop, the one-shot response, and the client-side decode. The POSIX Unix
// socket (socket_posix.go) and the Windows named pipe (socket_windows.go)
// differ only in how the endpoint is opened, protected and dialed.
package pairingdisplay

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"time"
)

// serveSocket accepts one-shot connections until ln is closed by
// stopSocketLocked (Accept then returns an error and the loop exits;
// there is nothing to distinguish "closed on purpose" from a real listener
// error here, and nothing to retry either way).
func (m *Manager) serveSocket(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		m.handleSocketConn(conn)
	}
}

// socketWriteTimeout bounds how long a single pull-command response write
// may take, so a slow/hung client can never wedge the accept loop's calling
// goroutine indefinitely.
const socketWriteTimeout = 5 * time.Second
const maxPendingResponseBytes = 8 << 10

func (m *Manager) handleSocketConn(conn net.Conn) {
	defer conn.Close()
	info := m.snapshotPending()
	raw, err := json.Marshal(info)
	if err != nil {
		return
	}
	_ = conn.SetWriteDeadline(time.Now().Add(socketWriteTimeout))
	_, _ = conn.Write(raw)
}

// snapshotPending returns the currently-pending code, if any and
// unexpired. The TTL timer (onExpire) normally clears m.pending exactly at
// expiry, but this re-checks time.Now().Before(expiresAt) defensively so a
// request racing the timer callback can never observe a technically-expired
// code (design doc's "never print an EXPIRED code" requirement, restated
// for this read path).
func (m *Manager) snapshotPending() PendingCodeInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pending == nil || !time.Now().Before(m.pending.expiresAt) {
		return PendingCodeInfo{}
	}
	return PendingCodeInfo{
		Pending:        true,
		Code:           m.pending.code,
		GrantRequestID: m.pending.grantRequestID,
		RequestedBy:    m.pending.requestedBy,
		ExpiresAt:      m.pending.expiresAt,
		TTLSeconds:     int(time.Until(m.pending.expiresAt).Round(time.Second) / time.Second),
	}
}

// readPendingResponse reads the server's one JSON PendingCodeInfo from an
// already-connected endpoint and decodes it.
func readPendingResponse(conn net.Conn, timeout time.Duration) (PendingCodeInfo, error) {
	var info PendingCodeInfo
	if err := conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return info, fmt.Errorf("set read deadline: %w", err)
	}
	raw, err := io.ReadAll(io.LimitReader(conn, maxPendingResponseBytes+1))
	if err != nil {
		return info, fmt.Errorf("read pairing-code response: %w", err)
	}
	if len(raw) > maxPendingResponseBytes {
		return info, fmt.Errorf("pairing-code response is too large")
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		return info, fmt.Errorf("decode pairing-code response: %w", err)
	}
	// Defense in depth: never trust an already-expired code even if the
	// server's own snapshot raced its TTL timer (see snapshotPending's
	// identical check on the server side).
	if info.Pending && !info.ExpiresAt.IsZero() && !time.Now().Before(info.ExpiresAt) {
		return PendingCodeInfo{}, nil
	}
	return info, nil
}
