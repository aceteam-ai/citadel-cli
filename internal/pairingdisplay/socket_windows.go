//go:build windows

// The pull-command endpoint on Windows (citadel #962, follow-up to #659 P1).
//
// POSIX protects <stateDir>/pairing.sock with its 0600 file mode. That does
// not carry over: Go's os.Chmod on Windows only toggles the read-only
// attribute and sets no ACL. So Windows serves the code over a named pipe
// instead, and the access boundary is the pipe's own DACL (pipeSDDL): only
// the worker's account and elevated Administrators may open it, enforced by
// the kernel at open time. Three further properties close the gaps a named
// pipe would otherwise have:
//
//   - The pipe is created with FILE_FLAG_FIRST_PIPE_INSTANCE (go-winio does
//     this for the first ListenPipe instance), so if another account
//     already holds the name the worker fails to listen rather than share
//     it with that account.
//   - go-winio sets PIPE_REJECT_REMOTE_CLIENTS, so the pipe is never
//     reachable over SMB from another machine.
//   - The client dials at the Identification impersonation level, so the
//     server can never act as an elevated client, and it refuses a server
//     whose process runs as an account other than its own, LocalSystem or
//     the node config dir's owner (pipeServerAllowed). A squatter therefore
//     cannot hand the operator a code of its choosing.
//
// The DACL is built with SDDL through go-winio, as internal/localipc does
// for the local serve pipe; this package stays a leaf and does not import
// internal/network's ACL helpers.
package pairingdisplay

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"time"

	"github.com/tailscale/go-winio"
	"golang.org/x/sys/windows"
)

// currentUserSID is this process's user SID.
func currentUserSID() (*windows.SID, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("read the current user SID: %w", err)
	}
	return user.User.Sid, nil
}

// pipePath resolves stateDir to an absolute path before deriving the pipe
// name, so a relative and an absolute spelling of one dir agree.
func pipePath(stateDir string) string {
	if stateDir == "" {
		return ""
	}
	if abs, err := filepath.Abs(stateDir); err == nil {
		stateDir = abs
	}
	return pipeNameForStateDir(stateDir)
}

// startSocketLocked begins serving the pull-command pipe for the
// currently-pending code. Called under m.mu, from Show. A failure is logged
// and never affects the console-delivery ShowOutcome, exactly as on POSIX.
func (m *Manager) startSocketLocked() {
	path := pipePath(m.stateDir)
	if path == "" {
		return // no state dir configured; pull-command unavailable
	}
	sid, err := currentUserSID()
	if err != nil {
		m.logf("pairing-display: pull-command pipe unavailable: %v", err)
		return
	}
	ln, err := winio.ListenPipe(path, &winio.PipeConfig{
		SecurityDescriptor: pipeSDDL(sid.String()),
	})
	if err != nil {
		m.logf("pairing-display: pull-command pipe unavailable (is the name held by another process?): %v", err)
		return
	}
	m.listener = ln
	go m.serveSocket(ln)
}

// stopSocketLocked closes the pull-command pipe, if one is listening.
// Called under m.mu, from clearPendingLocked. A named pipe leaves nothing on
// disk, so there is no file to remove.
func (m *Manager) stopSocketLocked() {
	if m.listener == nil {
		return
	}
	_ = m.listener.Close()
	m.listener = nil
}

// RequestPendingCode queries a locally-running citadel work/control-center
// process for its currently-pending pairing code, over the pull-command
// pipe. stateDir MUST be network.GetNodeConfigDir(), as on POSIX.
//
// Returns (Pending: false, nil error) when no worker is serving the pipe
// (nothing is pending, or no worker runs). Access denied (the caller is
// neither the worker's account nor an elevated administrator), a server
// running as an unexpected account, and any dial/read/decode failure are
// returned as errors.
func RequestPendingCode(stateDir string, timeout time.Duration) (PendingCodeInfo, error) {
	var info PendingCodeInfo
	path := pipePath(stateDir)
	if path == "" {
		return info, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	conn, err := winio.DialPipeAccessImpLevel(ctx, path,
		windows.GENERIC_READ|windows.GENERIC_WRITE, winio.PipeImpLevelIdentification)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return info, nil
		}
		if errors.Is(err, fs.ErrPermission) || errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return info, fmt.Errorf("access denied opening the pairing-code pipe (run as the node's worker account, or from an elevated prompt): %w", err)
		}
		return info, fmt.Errorf("connect to pairing-code pipe: %w", err)
	}
	defer conn.Close()

	if err := checkPipeServer(conn, stateDir); err != nil {
		return info, err
	}
	return readPendingResponse(conn, timeout)
}

// checkPipeServer refuses a pipe served by a process whose account
// pipeServerAllowed does not accept. It runs before any byte is read.
func checkPipeServer(conn any, stateDir string) error {
	f, ok := conn.(interface{ Fd() uintptr })
	if !ok {
		return errors.New("pairing-code pipe: not a named pipe")
	}
	var pid uint32
	if err := windows.GetNamedPipeServerProcessId(windows.Handle(f.Fd()), &pid); err != nil {
		return fmt.Errorf("pairing-code pipe: identify the serving process: %w", err)
	}
	serverSID, err := processUserSID(pid)
	if err != nil {
		return fmt.Errorf("pairing-code pipe: identify the serving account: %w", err)
	}
	clientSID, err := currentUserSID()
	if err != nil {
		return err
	}
	if !pipeServerAllowed(serverSID, clientSID.String(), dirOwnerSID(stateDir)) {
		return fmt.Errorf("pairing-code pipe is served by account %s, which is not this account, LocalSystem or the node config dir's owner; refusing to trust it", serverSID)
	}
	return nil
}

func processUserSID(pid uint32) (string, error) {
	ph, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(ph)
	var tok windows.Token
	if err := windows.OpenProcessToken(ph, windows.TOKEN_QUERY, &tok); err != nil {
		return "", err
	}
	defer tok.Close()
	user, err := tok.GetTokenUser()
	if err != nil {
		return "", err
	}
	return user.User.Sid.String(), nil
}

// dirOwnerSID returns the owner SID of stateDir, or "" when it cannot be
// read (the caller then trusts only its own account and LocalSystem).
func dirOwnerSID(stateDir string) string {
	sd, err := windows.GetNamedSecurityInfo(stateDir, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return ""
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return ""
	}
	return owner.String()
}
