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
	// MaxInFlight is the socket's own concurrent-request cap (default
	// DefaultMaxInFlight) and BodyReadTimeout how long a client may take to send
	// its body (default DefaultBodyReadTimeout). Loopback lanes have their own.
	MaxInFlight     int
	BodyReadTimeout time.Duration
	// Logf receives one line per refused connection streak and each lifecycle
	// event. Never receives request content.
	Logf func(format string, args ...any)
}

// afterDirCheck is a test seam: it runs after the socket's directory has been
// opened and verified, the window in which a path-based implementation could be
// redirected by replacing the directory.
var afterDirCheck func()

// afterMkdir is a test seam: it runs between creating the socket directory and
// opening it, the window in which the new name could be swapped for another
// directory.
var afterMkdir func()

// nodeUID is the user the directory must belong to. A variable so a test can
// stand in for a directory owned by someone else without needing root.
var nodeUID = os.Getuid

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

// openSocketDir makes sure the socket's directory exists and is usable by the
// admitted users, and returns an open handle to it. Every later step (the stale
// socket removal, the bind, the chmod, the cleanup) goes through that handle, so
// replacing the directory or one of its ancestors with a symlink after this
// check cannot redirect them: the checks below were made on the very directory
// the handle refers to.
//
// It never changes a directory this call did not create.
//
//   - Missing: created (one level) with the intended mode.
//   - Existing and dedicated (empty, or holding only the socket itself): it is
//     this feature's own directory from an earlier start, so its mode may be
//     brought to the intended one.
//   - Existing and anything else (for example /run or a home directory): left
//     exactly as it is. It must already be owned by this user, not writable by
//     group or others, and, when another user must reach the socket, traversable
//     by others; otherwise the start is refused with a message saying so. Putting
//     the socket in a shared directory is allowed only if it already fits.
//
// A directory another user owns or can write to is refused: that user could
// otherwise swap the socket for a link between our checks and our calls.
func openSocketDir(dir, sockName string, mode os.FileMode, needOthers bool) (*os.File, error) {
	// Create the directory through a handle on its parent rather than by path:
	// the parent is resolved once, and the mkdir and the open below both go
	// through that one handle, so the parent cannot be swapped between them.
	// O_PATH: mkdirat and openat need only search permission on the parent, as the
	// path-based calls this replaces did, not read permission.
	pfd, err := unix.Open(filepath.Dir(dir), unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSocketUnsafe, err)
	}
	defer unix.Close(pfd)
	base := filepath.Base(dir)
	created := false
	if err := unix.Mkdirat(pfd, base, uint32(mode.Perm())); err == nil {
		created = true
	} else if !errors.Is(err, unix.EEXIST) {
		return nil, fmt.Errorf("%w: %v", ErrSocketUnsafe, err)
	}
	if created && afterMkdir != nil {
		afterMkdir()
	}
	// O_NOFOLLOW: a symlink at the final component is refused, not followed.
	fd, err := unix.Openat(pfd, base, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("%w: %s is not a directory this node can use (is it a symlink?): %v", ErrSocketUnsafe, dir, err)
	}
	f := os.NewFile(uintptr(fd), dir)
	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
		}
	}()
	info, err := f.Stat()
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("%w: %s is not a directory", ErrSocketUnsafe, dir)
	}
	st, isStat := info.Sys().(*syscall.Stat_t)
	if !isStat || int(st.Uid) != nodeUID() {
		return nil, fmt.Errorf("%w: %s is not owned by the user running the node", ErrSocketUnsafe, dir)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("%w: %s is writable by group or other users", ErrSocketUnsafe, dir)
	}
	switch {
	case created:
		// The name was ours a moment ago, but only the open handle proves what
		// it now refers to: it must be the empty directory just made (owned by
		// the node user, checked above, with no more permission than asked for;
		// the umask can only remove bits). Anything else was swapped in.
		if info.Mode().Perm()&^mode.Perm() != 0 {
			return nil, fmt.Errorf("%w: %s is not the directory that was just created (unexpected mode %o)", ErrSocketUnsafe, dir, info.Mode().Perm())
		}
		if empty, err := dirIsEmpty(f); err != nil || !empty {
			return nil, fmt.Errorf("%w: %s is not the directory that was just created (it is not empty)", ErrSocketUnsafe, dir)
		}
		// Mkdir honors the umask; set the exact mode on the directory we made.
		if err := f.Chmod(mode); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrSocketUnsafe, err)
		}
	case info.Mode().Perm() != mode && dedicatedSocketDir(f, sockName):
		if err := f.Chmod(mode); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrSocketUnsafe, err)
		}
	case needOthers && info.Mode().Perm()&0o001 == 0:
		return nil, fmt.Errorf("%w: %s (mode %o) cannot be traversed by the other admitted users, and it is not a dedicated socket directory so its mode is left alone; use a directory used only for the socket", ErrSocketUnsafe, dir, info.Mode().Perm())
	}
	ok = true
	return f, nil
}

// dirIsEmpty reports whether the open directory has no entries.
func dirIsEmpty(dir *os.File) (bool, error) {
	entries, err := dir.ReadDir(-1)
	return len(entries) == 0, err
}

// dedicatedSocketDir reports whether the open directory holds nothing but
// (possibly) the socket.
func dedicatedSocketDir(dir *os.File, sockName string) bool {
	entries, err := dir.ReadDir(-1)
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

// fdPath names name inside the open directory through procfs. A unix socket bind
// resolves it to the directory the descriptor refers to, wherever that directory
// is now linked.
func fdPath(dir *os.File, name string) string {
	return fmt.Sprintf("/proc/self/fd/%d/%s", dir.Fd(), name)
}

// sameInode reports whether a and b are the same file.
func sameInode(a, b *unix.Stat_t) bool { return a.Dev == b.Dev && a.Ino == b.Ino }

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
	if err := CheckSocketPath(cfg.Path); err != nil {
		return err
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
	name := filepath.Base(cfg.Path)
	dir, err := openSocketDir(filepath.Dir(cfg.Path), name, dirMode, needOthers)
	if err != nil {
		return err
	}
	defer dir.Close()
	if afterDirCheck != nil {
		afterDirCheck()
	}
	dfd := int(dir.Fd())

	// A leftover socket from an earlier run is removed, relative to the verified
	// directory and without following a link at the name. Anything else there is
	// left alone and refused.
	var old unix.Stat_t
	switch err := unix.Fstatat(dfd, name, &old, unix.AT_SYMLINK_NOFOLLOW); {
	case err == nil:
		if old.Mode&unix.S_IFMT != unix.S_IFSOCK || int(old.Uid) != os.Getuid() {
			return ErrSocketUnsafe
		}
		if err := unix.Unlinkat(dfd, name, 0); err != nil {
			return fmt.Errorf("%w: %v", ErrSocketUnsafe, err)
		}
	case !errors.Is(err, unix.ENOENT):
		return ErrSocketUnsafe
	}

	// No umask juggling (it is process-wide): the socket is chmodded right after
	// it is created, before the accept loop starts, and admission is by peer uid
	// at accept, so a connection made in that instant is still checked.
	bindPath := fdPath(dir, name)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: bindPath, Net: "unix"})
	if err != nil {
		return fmt.Errorf("mesh chat client socket: listen: %w", err)
	}
	ln.SetUnlinkOnClose(false)
	var created unix.Stat_t
	statErr := unix.Fstatat(dfd, name, &created, unix.AT_SYMLINK_NOFOLLOW)
	defer func() {
		_ = ln.Close()
		// Remove only the socket this call created.
		var cur unix.Stat_t
		if statErr == nil && unix.Fstatat(dfd, name, &cur, unix.AT_SYMLINK_NOFOLLOW) == nil && sameInode(&created, &cur) {
			_ = unix.Unlinkat(dfd, name, 0)
		}
	}()
	if statErr != nil || created.Mode&unix.S_IFMT != unix.S_IFSOCK {
		return fmt.Errorf("%w: the socket was not created where expected", ErrSocketUnsafe)
	}
	if err := chmodSocketAt(dfd, name, &created, sockMode); err != nil {
		return fmt.Errorf("mesh chat client socket: chmod: %w", err)
	}

	srv := &http.Server{
		Handler:           newLimitHandler(cfg.Handler, cfg.MaxInFlight, cfg.BodyReadTimeout),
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

// chmodSocketAt sets the mode of the socket name inside the directory dfd without
// following a link: the name is opened O_PATH|O_NOFOLLOW, shown to be the socket
// this call created, and changed through that descriptor, so a replacement of the
// name after the check changes nothing else.
func chmodSocketAt(dfd int, name string, want *unix.Stat_t, mode os.FileMode) error {
	pfd, err := unix.Openat(dfd, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(pfd)
	var got unix.Stat_t
	if err := unix.Fstat(pfd, &got); err != nil {
		return err
	}
	if got.Mode&unix.S_IFMT != unix.S_IFSOCK || !sameInode(want, &got) {
		return fmt.Errorf("%w: the socket was replaced while it was being set up", ErrSocketUnsafe)
	}
	return os.Chmod(fmt.Sprintf("/proc/self/fd/%d", pfd), mode)
}
