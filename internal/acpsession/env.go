package acpsession

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
)

// EnvNames is the entire set of environment variable names the child receives.
// Nothing else from this process, a prompt or the ACP stream is passed on.
var EnvNames = []string{"HOME", "PATH", "USER", "LOGNAME", "LANG", "TERM", "NO_COLOR"}

// Identity is the OS identity the harness runs as: the invoking user, whose
// home holds the harness's own signed-in seat. There is no privilege drop and
// no other user in this slice.
type Identity struct {
	User string
	Home string
	// Path is the PATH handed to the child (absolute entries only).
	Path string
}

// geteuid is a seam so the root refusal can be tested.
var geteuid = os.Geteuid

// CurrentIdentity returns the invoking user's identity. The home is the
// user's passwd home unless homeOverride is set, and the override must be an
// absolute, existing directory that others cannot write. A root process is
// refused: a seat belongs to a person, and running a harness as root would
// make the harness's reach root's reach.
func CurrentIdentity(homeOverride, processPath string) (Identity, error) {
	if geteuid() == 0 {
		return Identity{}, errors.New("the ACP supervisor must not run as root")
	}
	u, err := user.Current()
	if err != nil || u.Username == "" {
		return Identity{}, errors.New("the invoking user could not be resolved")
	}
	home := u.HomeDir
	if homeOverride != "" {
		home = homeOverride
	}
	id := Identity{User: u.Username, Home: home, Path: SanitizePath(processPath)}
	if err := id.Validate(); err != nil {
		return Identity{}, err
	}
	return id, nil
}

// Validate checks the identity is usable and safe to render into an env.
func (id Identity) Validate() error {
	clean := func(s string) bool { return s != "" && !strings.ContainsAny(s, "\x00\r\n=") }
	if !clean(id.User) || !clean(id.Home) || strings.ContainsAny(id.Path, "\x00\r\n") || id.Path == "" {
		return errors.New("identity has an empty or malformed user, home or PATH")
	}
	if err := CheckDir(id.Home); err != nil {
		return fmt.Errorf("home: %w", err)
	}
	return nil
}

// Dir is a working directory that has been resolved once and checked: its
// real path (symlinks followed a single time, here), an open handle that pins
// its identity, and the guarantee that neither it nor any ancestor can be
// changed by another user. Recheck repeats the check by path against the pinned
// identity, so a directory (or a parent) swapped after the first check is
// caught before the harness is started in it again.
type Dir struct {
	// Path is the resolved, clean, absolute path. Use it, not the path that was
	// passed to OpenDir, for everything after the check.
	Path string

	mu   sync.Mutex
	f    *os.File
	id   os.FileInfo
	done bool
}

// ErrDirChanged is returned when a checked directory no longer is what was
// checked.
var ErrDirChanged = errors.New("working directory changed since it was checked")

// OpenDir resolves dir (a clean absolute path) once and checks it. The
// directory itself must be owned by the invoking user and writable by nobody
// else (no world write bit, and no group write bit except for the user's own
// primary group). Every ancestor must be owned by the
// invoking user or root and either not writable by group or others or sticky, so
// no one else can rename the directory (or a parent) away and put another in
// its place. The returned Dir holds an open handle until Close.
func OpenDir(dir string) (*Dir, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || strings.ContainsAny(dir, "\x00\r\n") {
		return nil, errors.New("must be a clean absolute path")
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, errors.New("is not a directory")
	}
	f, err := openDirNoFollow(real)
	if err != nil {
		return nil, errors.New("is not a directory")
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, errors.New("is not a directory")
	}
	if err := checkDirInfo(real, st); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &Dir{Path: real, f: f, id: st}, nil
}

// checkDirInfo checks the directory itself and its ancestors.
func checkDirInfo(real string, st os.FileInfo) error {
	if !st.IsDir() {
		return errors.New("is not a directory")
	}
	if writableByOthers(st) {
		return errors.New("is writable by others")
	}
	if !ownedByCurrentUser(st) {
		return errors.New("is not owned by the invoking user")
	}
	for p := filepath.Dir(real); ; p = filepath.Dir(p) {
		ps, err := os.Stat(p)
		if err != nil || !ps.IsDir() {
			return errors.New("has an unreadable parent directory")
		}
		if uid, ok := ownerUID(ps); ok && uid != os.Geteuid() && uid != 0 {
			return errors.New("has a parent directory owned by another user")
		}
		if writableByOthers(ps) && ps.Mode()&os.ModeSticky == 0 {
			return errors.New("has a parent directory that others can write")
		}
		if filepath.Dir(p) == p {
			return nil
		}
	}
}

// writableByOthers reports whether anyone but the owner can write the
// directory: any world-write bit, or a group-write bit whose group is not the
// invoking user's own primary group. Allowing the primary group keeps the
// common user-private-group setup (umask 002) working; on a system where users
// share a primary group, members of that group are therefore not excluded.
func writableByOthers(st os.FileInfo) bool {
	perm := st.Mode().Perm()
	if perm&0o002 != 0 {
		return true
	}
	if perm&0o020 != 0 {
		gid, ok := groupGID(st)
		return !ok || gid != os.Getegid()
	}
	return false
}

// Recheck verifies by path that the directory is still the one that was
// opened, still not a symlink, and still passes every check.
func (d *Dir) Recheck() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.done {
		return ErrDirChanged
	}
	now, err := os.Lstat(d.Path)
	if err != nil || !now.IsDir() || !os.SameFile(d.id, now) {
		return ErrDirChanged
	}
	if cur, err := d.f.Stat(); err != nil || !os.SameFile(d.id, cur) {
		return ErrDirChanged
	}
	if err := checkDirInfo(d.Path, now); err != nil {
		return fmt.Errorf("%w: %v", ErrDirChanged, err)
	}
	return nil
}

// Close releases the handle. It is safe to call more than once.
func (d *Dir) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.done {
		return nil
	}
	d.done = true
	return d.f.Close()
}

// CheckDir refuses a directory the harness should not be pointed at; see
// OpenDir for the rules. It resolves symlinks for the check and holds nothing.
func CheckDir(dir string) error {
	d, err := OpenDir(dir)
	if err != nil {
		return err
	}
	return d.Close()
}

// SanitizePath keeps only the absolute entries of a PATH list.
func SanitizePath(p string) string {
	var out []string
	for _, e := range strings.Split(p, string(os.PathListSeparator)) {
		if e != "" && filepath.IsAbs(e) && !strings.ContainsAny(e, "\x00\r\n") {
			out = append(out, e)
		}
	}
	return strings.Join(out, string(os.PathListSeparator))
}

// Env builds the child's entire environment from the identity.
func (id Identity) Env() []string {
	return []string{
		"HOME=" + id.Home, "PATH=" + id.Path, "USER=" + id.User, "LOGNAME=" + id.User,
		"LANG=C.UTF-8", "TERM=dumb", "NO_COLOR=1",
	}
}
