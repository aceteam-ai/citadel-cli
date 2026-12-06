//go:build linux

package meshclient

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// ErrSocketUnsafe is returned when the socket location cannot be made safe: the
// directory is a symlink, belongs to someone else, or is writable by others, or a
// non-socket sits at the path.
var ErrSocketUnsafe = errors.New("mesh chat client socket location is not safe")

// Config configures Serve.
type Config struct {
	// Path is the socket path. Its directory is created if missing (one level).
	Path string
	// AllowedUIDs is the explicit allowlist. Empty refuses to serve at all.
	AllowedUIDs []uint32
	Handler     http.Handler
	// Logf receives one line per refused connection streak and each lifecycle
	// event. Never receives request content.
	Logf func(format string, args ...any)
}

// peerUID reads the connecting process's uid from the kernel. A variable so the
// admission wrapper can be exercised with a fixed answer.
var peerUID = func(c *net.UnixConn) (uint32, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *unix.Ucred
	var cerr error
	if err := raw.Control(func(fd uintptr) {
		cred, cerr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if cerr != nil || cred == nil {
		return 0, fmt.Errorf("SO_PEERCRED unavailable: %v", cerr)
	}
	return cred.Uid, nil
}

// admitListener closes every connection whose peer uid is not allowed before the
// HTTP layer reads a byte from it.
type admitListener struct {
	*net.UnixListener
	allowed []uint32
	refused atomic.Int64
	logf    func(string, ...any)
}

func (l *admitListener) Accept() (net.Conn, error) {
	for {
		c, err := l.UnixListener.AcceptUnix()
		if err != nil {
			return nil, err
		}
		uid, uerr := peerUID(c)
		if uerr != nil || !Admit(uid, l.allowed) {
			_ = c.Close()
			if n := l.refused.Add(1); n == 1 || n%100 == 0 {
				l.logf("mesh chat client socket: refused %d connection(s) from users not on the allowlist", n)
			}
			continue
		}
		return c, nil
	}
}

// checkSocketDir makes sure the socket's directory exists and is usable by the
// admitted users, and never changes a directory this call did not create.
//
//   - Missing: created (one level) with the intended mode.
//   - Existing and dedicated (empty, or holding only the socket itself): it is
//     this feature's own directory from an earlier start, so its mode may be
//     brought to the intended one.
//   - Existing and anything else (for example /run or a home directory): left
//     exactly as it is. It must already be owned by this user, not writable by
//     others, and, when another user must reach the socket, traversable by
//     others; otherwise the start is refused with a message saying so. Putting
//     the socket in a shared directory is allowed only if it already fits.
func checkSocketDir(dir, sockName string, mode os.FileMode, needOthers bool) error {
	created := false
	if err := os.Mkdir(dir, mode); err == nil {
		created = true
	} else if !os.IsExist(err) {
		return fmt.Errorf("%w: %v", ErrSocketUnsafe, err)
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("%w: %s is not a directory", ErrSocketUnsafe, dir)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%w: %s is not owned by the user running the node", ErrSocketUnsafe, dir)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%w: %s is writable by other users", ErrSocketUnsafe, dir)
	}
	if created {
		// Mkdir honors the umask; set the exact mode on the directory we made.
		if err := os.Chmod(dir, mode); err != nil {
			return fmt.Errorf("%w: %v", ErrSocketUnsafe, err)
		}
		return nil
	}
	if info.Mode().Perm() != mode && dedicatedSocketDir(dir, sockName) {
		if err := os.Chmod(dir, mode); err != nil {
			return fmt.Errorf("%w: %v", ErrSocketUnsafe, err)
		}
		return nil
	}
	if needOthers && info.Mode().Perm()&0o001 == 0 {
		return fmt.Errorf("%w: %s (mode %o) cannot be traversed by the other admitted users, and it is not a dedicated socket directory so its mode is left alone; use a directory used only for the socket", ErrSocketUnsafe, dir, info.Mode().Perm())
	}
	return nil
}

// dedicatedSocketDir reports whether dir holds nothing but (possibly) the socket.
func dedicatedSocketDir(dir, sockName string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.Name() != sockName {
			return false
		}
	}
	return true
}

// Serve listens on cfg.Path and serves cfg.Handler until ctx ends, admitting only
// users in cfg.AllowedUIDs. An empty allowlist returns an error without creating
// anything: the default is no socket.
func Serve(ctx context.Context, cfg Config) error {
	if len(cfg.AllowedUIDs) == 0 {
		return errors.New("mesh chat client socket: empty allowlist, not serving")
	}
	if cfg.Handler == nil || cfg.Path == "" {
		return errors.New("mesh chat client socket: handler and path required")
	}
	logf := cfg.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	dirMode, sockMode := SocketModes(cfg.AllowedUIDs, uint32(os.Getuid()))
	needOthers := false
	for _, u := range cfg.AllowedUIDs {
		if u != uint32(os.Getuid()) {
			needOthers = true
		}
	}
	if err := checkSocketDir(filepath.Dir(cfg.Path), filepath.Base(cfg.Path), dirMode, needOthers); err != nil {
		return err
	}
	if st, err := os.Lstat(cfg.Path); err == nil {
		owner, ok := st.Sys().(*syscall.Stat_t)
		if st.Mode()&os.ModeSocket == 0 || !ok || int(owner.Uid) != os.Getuid() {
			return ErrSocketUnsafe
		}
		if err := os.Remove(cfg.Path); err != nil {
			return fmt.Errorf("%w: %v", ErrSocketUnsafe, err)
		}
	} else if !os.IsNotExist(err) {
		return ErrSocketUnsafe
	}

	// No umask juggling (it is process-wide): the socket is chmodded right after
	// it is created, before the accept loop starts, and admission is by peer uid
	// at accept, so a connection made in that instant is still checked.
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: cfg.Path, Net: "unix"})
	if err != nil {
		return fmt.Errorf("mesh chat client socket: listen: %w", err)
	}
	ln.SetUnlinkOnClose(false)
	created, statErr := os.Lstat(cfg.Path)
	defer func() {
		_ = ln.Close()
		if cur, err := os.Lstat(cfg.Path); err == nil && statErr == nil && os.SameFile(created, cur) {
			_ = os.Remove(cfg.Path)
		}
	}()
	if err := os.Chmod(cfg.Path, sockMode); err != nil {
		return fmt.Errorf("mesh chat client socket: chmod: %w", err)
	}

	srv := &http.Server{
		Handler:           cfg.Handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       30 * time.Second,
		// No WriteTimeout: a model stream can run for minutes.
	}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()
	logf("mesh chat client socket listening at %s for %d allowed user(s)", cfg.Path, len(cfg.AllowedUIDs))
	err = srv.Serve(&admitListener{UnixListener: ln, allowed: append([]uint32(nil), cfg.AllowedUIDs...), logf: logf})
	if ctx.Err() != nil || errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Supported reports whether this build can serve the client socket.
const Supported = true
