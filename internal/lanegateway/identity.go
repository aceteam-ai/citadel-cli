package lanegateway

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Identity refusals. The text is fixed: it names the rule, never a path or id.
var (
	ErrIdentityUnset      = errors.New("lane identity: harness identity is not set")
	ErrHarnessIsRoot      = errors.New("lane identity: the harness identity is root")
	ErrSameIdentity       = errors.New("lane identity: the harness identity is the key holder's identity")
	ErrStoreReadable      = errors.New("lane identity: the harness identity can read the sealed key store")
	ErrStoreUnverifiable  = errors.New("lane identity: the sealed key store could not be inspected")
	ErrIdentityUnsupport  = errors.New("lane identity: this platform cannot prove identity separation")
	ErrHolderIdentityGone = errors.New("lane identity: the key holder's own identity could not be read")
)

// FileInfo is what the check needs of a path: who owns it and its mode bits.
type FileInfo struct {
	UID, GID int
	Mode     fs.FileMode
	IsDir    bool
}

// IdentityConfig describes the separation to prove.
type IdentityConfig struct {
	// HarnessUID is the uid the harness really runs as (the uid the launcher
	// starts it with). A negative value means "not set" and is refused.
	HarnessUID int
	// HarnessGIDs are every group of that identity: its primary and
	// supplementary groups. The check cannot learn them for a user it is not.
	HarnessGIDs []int
	// Paths are the sealed key store: its key file and ciphertext directory, and
	// any directory holding the forwarder's state. Directories are checked with
	// everything below them.
	Paths []string

	// Seams. Nil means the real thing.
	HolderIDs func() ([]int, error)               // real, effective and saved uid of this process
	Stat      func(path string) (FileInfo, error) // does not follow a final symlink
	ReadDir   func(path string) ([]string, error) // entry names
	Resolve   func(path string) (string, error)   // symlink resolution of an existing path
}

const maxEntries = 20000

// Check proves the harness identity is not the identity that holds the key and
// cannot read what holds it. It fails closed: whatever cannot be inspected is a
// refusal.
//
// What it proves is the classic uid/gid/mode rules. It does not evaluate ACLs,
// capabilities or mandatory access control, and it does not know a uid's group
// membership beyond HarnessGIDs.
func Check(cfg IdentityConfig) error {
	if cfg.HarnessUID < 0 {
		return ErrIdentityUnset
	}
	if cfg.HarnessUID == 0 {
		return ErrHarnessIsRoot
	}
	holderIDs := cfg.HolderIDs
	if holderIDs == nil {
		holderIDs = defaultHolderIDs
	}
	ids, err := holderIDs()
	if err != nil || len(ids) == 0 {
		return ErrHolderIdentityGone
	}
	// A process whose real, effective or saved uid is the harness's can have its
	// memory read (and its saved uid regained) by that identity.
	for _, id := range ids {
		if id == cfg.HarnessUID {
			return ErrSameIdentity
		}
	}
	if len(cfg.Paths) == 0 {
		return ErrStoreUnverifiable
	}
	c := checker{cfg: cfg, groups: map[int]bool{}}
	for _, g := range cfg.HarnessGIDs {
		c.groups[g] = true
	}
	c.stat, c.readDir, c.resolve = cfg.Stat, cfg.ReadDir, cfg.Resolve
	if c.stat == nil {
		c.stat = defaultStat
	}
	if c.readDir == nil {
		c.readDir = defaultReadDir
	}
	if c.resolve == nil {
		c.resolve = filepath.EvalSymlinks
	}
	for _, p := range cfg.Paths {
		if err := c.path(p); err != nil {
			return err
		}
	}
	return nil
}

type checker struct {
	cfg     IdentityConfig
	groups  map[int]bool
	stat    func(string) (FileInfo, error)
	readDir func(string) ([]string, error)
	resolve func(string) (string, error)
	seen    int
}

// allows reports whether the harness identity has the permission bit (4 read,
// 2 write, 1 execute) on a file, by the class POSIX picks: owner, then group,
// then other.
func (c *checker) allows(fi FileInfo, bit fs.FileMode) bool {
	perm := fi.Mode.Perm()
	switch {
	case fi.UID == c.cfg.HarnessUID:
		return perm&(bit<<6) != 0
	case c.groups[fi.GID]:
		return perm&(bit<<3) != 0
	default:
		return perm&bit != 0
	}
}

// path checks one configured path: it resolves symlinks, requires the harness to
// be unable to traverse to it or unable to read it, then walks what is below.
func (c *checker) path(p string) error {
	if !filepath.IsAbs(p) {
		return ErrStoreUnverifiable
	}
	real, err := c.resolve(filepath.Clean(p))
	if errors.Is(err, fs.ErrNotExist) {
		return nil // nothing there: nothing to read
	}
	if err != nil {
		return ErrStoreUnverifiable
	}
	// Reachability: every directory above the path must let the harness in.
	// Ownership by the harness identity is refused outright (it could also
	// change the mode).
	reachable := true
	dir := "/"
	for _, part := range strings.Split(strings.Trim(real, "/"), "/") {
		if part == "" {
			continue
		}
		fi, err := c.stat(dir)
		if err != nil {
			return ErrStoreUnverifiable
		}
		if fi.UID == c.cfg.HarnessUID {
			return ErrSameIdentity
		}
		if !c.allows(fi, 1) {
			reachable = false
		}
		dir = filepath.Join(dir, part)
	}
	last, err := c.stat(real)
	if err != nil {
		return ErrStoreUnverifiable
	}
	if last.UID == c.cfg.HarnessUID {
		return ErrSameIdentity
	}
	if !reachable {
		// The ancestors keep the harness out, but the entries below are still
		// walked for ownership: a store owned by the harness is a refusal either way.
		return c.owned(real, last)
	}
	return c.walk(real, last)
}

// owned refuses any entry the harness identity owns, below an unreachable path.
func (c *checker) owned(p string, fi FileInfo) error {
	c.seen++
	if c.seen > maxEntries {
		return ErrStoreUnverifiable
	}
	if fi.UID == c.cfg.HarnessUID {
		return ErrSameIdentity
	}
	if !fi.IsDir {
		return nil
	}
	names, err := c.readDir(p)
	if err != nil {
		return ErrStoreUnverifiable
	}
	for _, n := range names {
		child := filepath.Join(p, n)
		cfi, err := c.stat(child)
		if err != nil {
			return ErrStoreUnverifiable
		}
		if err := c.owned(child, cfi); err != nil {
			return err
		}
	}
	return nil
}

// walk refuses an entry the harness could read (or, for a directory, list or
// enter), then descends.
func (c *checker) walk(p string, fi FileInfo) error {
	c.seen++
	if c.seen > maxEntries {
		return ErrStoreUnverifiable
	}
	if fi.UID == c.cfg.HarnessUID {
		return ErrSameIdentity
	}
	if fi.Mode&fs.ModeSymlink != 0 {
		return ErrStoreUnverifiable
	}
	if fi.IsDir {
		if c.allows(fi, 4) || c.allows(fi, 1) {
			return ErrStoreReadable
		}
	} else if c.allows(fi, 4) {
		return ErrStoreReadable
	}
	if !fi.IsDir {
		return nil
	}
	names, err := c.readDir(p)
	if err != nil {
		return ErrStoreUnverifiable
	}
	for _, n := range names {
		child := filepath.Join(p, n)
		cfi, err := c.stat(child)
		if err != nil {
			return ErrStoreUnverifiable
		}
		if err := c.walk(child, cfi); err != nil {
			return err
		}
	}
	return nil
}

func defaultReadDir(p string) ([]string, error) {
	ents, err := os.ReadDir(p)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(ents))
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out, nil
}
