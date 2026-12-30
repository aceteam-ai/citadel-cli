//go:build windows

package localipc

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"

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

// PipePath is the endpoint's pipe name for this user. stateDir is not part of
// it: the SID already makes it per user.
func PipePath() (string, error) {
	sid, err := currentUserSID()
	if err != nil {
		return "", err
	}
	return pipePrefix + sid.String(), nil
}

// Listen creates the pipe. winio creates the first instance with
// FILE_FLAG_FIRST_PIPE_INSTANCE, so if any process already holds the name
// (including a squatter from another account) Listen fails instead of sharing
// it. The DACL grants only this user.
func Listen(_ string) (net.Listener, error) {
	sid, err := currentUserSID()
	if err != nil {
		return nil, err
	}
	path := pipePrefix + sid.String()
	ln, err := winio.ListenPipe(path, &winio.PipeConfig{
		SecurityDescriptor: "D:P(A;;GA;;;" + sid.String() + ")",
		MessageMode:        true,
		InputBufferSize:    256 * 1024,
		OutputBufferSize:   256 * 1024,
	})
	if err != nil {
		return nil, fmt.Errorf("open the local serve pipe (is another citadel local serve running?): %w", err)
	}
	return &ownerListener{Listener: ln, sid: sid}, nil
}

type ownerListener struct {
	net.Listener
	sid *windows.SID
}

func (l *ownerListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if err := checkPipePeer(c, l.sid, false); err != nil {
			_ = c.Close()
			continue
		}
		return c, nil
	}
}

// Dial connects to this user's pipe and verifies that the server process runs
// as this user before any byte is sent.
func Dial(ctx context.Context, _ string) (net.Conn, error) {
	sid, err := currentUserSID()
	if err != nil {
		return nil, err
	}
	c, err := winio.DialPipeAccessImpLevel(ctx, pipePrefix+sid.String(),
		windows.GENERIC_READ|windows.GENERIC_WRITE, winio.PipeImpLevelIdentification)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return nil, ErrNotServing
		}
		return nil, err
	}
	if err := checkPipePeer(c, sid, true); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// checkPipePeer compares the user of the process at the other end of c with
// sid. server selects which end: the server when dialing, the client when
// accepting.
func checkPipePeer(c net.Conn, sid *windows.SID, server bool) error {
	f, ok := c.(interface{ Fd() uintptr })
	if !ok {
		return fmt.Errorf("%w: not a named pipe", ErrNotOwner)
	}
	h := windows.Handle(f.Fd())
	var pid uint32
	var err error
	if server {
		err = windows.GetNamedPipeServerProcessId(h, &pid)
	} else {
		err = windows.GetNamedPipeClientProcessId(h, &pid)
	}
	if err != nil {
		return fmt.Errorf("%w: %v", ErrNotOwner, err)
	}
	ph, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return fmt.Errorf("%w: open peer process: %v", ErrNotOwner, err)
	}
	defer windows.CloseHandle(ph)
	var tok windows.Token
	if err := windows.OpenProcessToken(ph, windows.TOKEN_QUERY, &tok); err != nil {
		return fmt.Errorf("%w: open peer token: %v", ErrNotOwner, err)
	}
	defer tok.Close()
	user, err := tok.GetTokenUser()
	if err != nil {
		return fmt.Errorf("%w: read peer user: %v", ErrNotOwner, err)
	}
	if !windows.EqualSid(user.User.Sid, sid) {
		return fmt.Errorf("%w: peer runs as %s", ErrNotOwner, user.User.Sid.String())
	}
	return nil
}
