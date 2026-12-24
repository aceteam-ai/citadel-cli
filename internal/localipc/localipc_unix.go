//go:build !windows

package localipc

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"syscall"
)

// maxSocketPath stays under the smallest sun_path in use (104 bytes on macOS,
// including the terminating NUL).
const maxSocketPath = 100

// SocketPath is where the endpoint for the local state dir lives.
func SocketPath(stateDir string) string {
	return filepath.Join(stateDir, dirName, socketName)
}

// Listen opens the endpoint. The caller must already hold the local co-browse
// owner lock: that lock is what makes any socket file left at the path stale,
// so Listen may remove it.
func Listen(stateDir string) (net.Listener, error) {
	dir := filepath.Join(stateDir, dirName)
	path := SocketPath(stateDir)
	if len(path) > maxSocketPath {
		return nil, fmt.Errorf("the local serve socket path is too long for this OS (%d bytes): %s", len(path), path)
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create %s: %w", stateDir, err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, fmt.Errorf("create %s: %w", dir, err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if err := checkOwnedDir(dir, fi); err != nil {
		return nil, err
	}
	if fi.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return nil, fmt.Errorf("make %s owner-only: %w", dir, err)
		}
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode().Type() != fs.ModeSocket {
			return nil, fmt.Errorf("%s exists and is not a socket; remove it and try again", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("remove stale %s: %w", path, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("make %s owner-only: %w", path, err)
	}
	return &ownerListener{Listener: ln}, nil
}

// ownerListener drops every connection whose peer is another account.
type ownerListener struct{ net.Listener }

func (l *ownerListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if err := checkPeer(c); err != nil {
			_ = c.Close()
			continue
		}
		return c, nil
	}
}

// Dial connects to the endpoint for the local state dir. It returns
// ErrNotServing when nothing is listening, and refuses (ErrNotOwner) a
// directory, socket or server that is not this user's.
func Dial(ctx context.Context, stateDir string) (net.Conn, error) {
	dir := filepath.Join(stateDir, dirName)
	path := SocketPath(stateDir)
	fi, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotServing
	}
	if err != nil {
		return nil, err
	}
	if err := checkOwnedDir(dir, fi); err != nil {
		return nil, err
	}
	if fi.Mode().Perm()&0o022 != 0 {
		// Someone else could have replaced the socket.
		return nil, fmt.Errorf("%w: %s is writable by other accounts", ErrNotOwner, dir)
	}
	sfi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotServing
	}
	if err != nil {
		return nil, err
	}
	if sfi.Mode().Type() != fs.ModeSocket || !ownedByMe(sfi) {
		return nil, fmt.Errorf("%w: %s", ErrNotOwner, path)
	}
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, fs.ErrNotExist) {
			// A socket left by a serve that is gone.
			return nil, ErrNotServing
		}
		return nil, err
	}
	if err := checkPeer(c); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

func checkOwnedDir(dir string, fi fs.FileInfo) error {
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("%w: %s is not a plain directory", ErrNotOwner, dir)
	}
	if !ownedByMe(fi) {
		return fmt.Errorf("%w: %s", ErrNotOwner, dir)
	}
	return nil
}

func ownedByMe(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}

// checkPeer verifies that the other end of c runs as this user.
func checkPeer(c net.Conn) error {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return fmt.Errorf("%w: not a Unix socket", ErrNotOwner)
	}
	uid, err := peerUID(uc)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrNotOwner, err)
	}
	if uid != os.Getuid() {
		return fmt.Errorf("%w: peer runs as uid %d", ErrNotOwner, uid)
	}
	return nil
}
