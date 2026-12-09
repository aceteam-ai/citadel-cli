package lanegateway

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// fakeFS is a path-to-FileInfo table with the three seams over it.
type fakeFS map[string]FileInfo

func (f fakeFS) stat(p string) (FileInfo, error) {
	fi, ok := f[p]
	if !ok {
		return FileInfo{}, fs.ErrNotExist
	}
	return fi, nil
}

func (f fakeFS) readDir(p string) ([]string, error) {
	var names []string
	for k := range f {
		if filepath.Dir(k) == p && k != p {
			names = append(names, filepath.Base(k))
		}
	}
	sort.Strings(names)
	return names, nil
}

func (f fakeFS) resolve(p string) (string, error) {
	if _, ok := f[p]; !ok {
		return "", fs.ErrNotExist
	}
	return p, nil
}

const (
	nodeUID    = 1000
	harnessUID = 2000
	harnessGID = 2000
	nodeGID    = 1000
)

func dir(mode fs.FileMode, uid, gid int) FileInfo {
	return FileInfo{UID: uid, GID: gid, Mode: mode | fs.ModeDir, IsDir: true}
}
func file(mode fs.FileMode, uid, gid int) FileInfo { return FileInfo{UID: uid, GID: gid, Mode: mode} }

// goodStore is a node directory only its owner can enter.
func goodStore() fakeFS {
	return fakeFS{
		"/":                     dir(0o755, 0, 0),
		"/node":                 dir(0o700, nodeUID, nodeGID),
		"/node/key":             file(0o600, nodeUID, nodeGID),
		"/node/creds":           dir(0o700, nodeUID, nodeGID),
		"/node/creds/lane.seal": file(0o600, nodeUID, nodeGID),
	}
}

func cfgFor(t *testing.T, fsys fakeFS, mod func(*IdentityConfig)) IdentityConfig {
	t.Helper()
	c := IdentityConfig{
		HarnessUID: harnessUID, HarnessGIDs: []int{harnessGID},
		Paths:     []string{"/node/key", "/node/creds"},
		HolderIDs: func() ([]int, error) { return []int{nodeUID, nodeUID, nodeUID}, nil },
		Stat:      fsys.stat, ReadDir: fsys.readDir, Resolve: fsys.resolve,
	}
	if mod != nil {
		mod(&c)
	}
	return c
}

func TestCheckPassesForASeparateIdentityThatCannotReachTheStore(t *testing.T) {
	if err := Check(cfgFor(t, goodStore(), nil)); err != nil {
		t.Fatal(err)
	}
}

func TestCheckRefusesTheHarnessBeingTheKeyHolder(t *testing.T) {
	for name, ids := range map[string][]int{
		"real uid":      {harnessUID, nodeUID, nodeUID},
		"effective uid": {nodeUID, harnessUID, nodeUID},
		"saved uid":     {nodeUID, nodeUID, harnessUID},
	} {
		ids := ids
		err := Check(cfgFor(t, goodStore(), func(c *IdentityConfig) { c.HolderIDs = func() ([]int, error) { return ids, nil } }))
		if !errors.Is(err, ErrSameIdentity) {
			t.Errorf("%s: %v, want ErrSameIdentity", name, err)
		}
	}
}

func TestCheckRefusesWhenTheHolderIdentityIsUnknown(t *testing.T) {
	for name, f := range map[string]func() ([]int, error){
		"error": func() ([]int, error) { return nil, errors.New("x") },
		"empty": func() ([]int, error) { return nil, nil },
	} {
		f := f
		if err := Check(cfgFor(t, goodStore(), func(c *IdentityConfig) { c.HolderIDs = f })); !errors.Is(err, ErrHolderIdentityGone) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCheckRefusesAnUnsetOrRootHarnessIdentity(t *testing.T) {
	if err := Check(cfgFor(t, goodStore(), func(c *IdentityConfig) { c.HarnessUID = -1 })); !errors.Is(err, ErrIdentityUnset) {
		t.Errorf("unset: %v", err)
	}
	if err := Check(cfgFor(t, goodStore(), func(c *IdentityConfig) { c.HarnessUID = 0 })); !errors.Is(err, ErrHarnessIsRoot) {
		t.Errorf("root: %v", err)
	}
}

func TestCheckRefusesAStoreTheHarnessCanRead(t *testing.T) {
	cases := map[string]struct {
		edit func(fakeFS)
		mod  func(*IdentityConfig)
		want error
	}{
		"world readable key": {edit: func(f fakeFS) {
			f["/"] = dir(0o755, 0, 0)
			f["/node"] = dir(0o755, nodeUID, nodeGID)
			f["/node/key"] = file(0o644, nodeUID, nodeGID)
		}, want: ErrStoreReadable},
		"group readable key in the harness group": {edit: func(f fakeFS) {
			f["/node"] = dir(0o750, nodeUID, harnessGID)
			f["/node/key"] = file(0o640, nodeUID, harnessGID)
		}, want: ErrStoreReadable},
		"world enterable store directory": {edit: func(f fakeFS) {
			f["/node"] = dir(0o755, nodeUID, nodeGID)
			f["/node/creds"] = dir(0o711, nodeUID, nodeGID)
		}, want: ErrStoreReadable},
		"readable sealed bundle": {edit: func(f fakeFS) {
			f["/node"] = dir(0o755, nodeUID, nodeGID)
			f["/node/creds"] = dir(0o700, nodeUID, nodeGID)
			f["/node/creds/lane.seal"] = file(0o604, nodeUID, nodeGID)
		}, want: ErrStoreReadable},
		"harness owns the key file": {edit: func(f fakeFS) {
			f["/node/key"] = file(0o600, harnessUID, harnessGID)
		}, want: ErrSameIdentity},
		"harness owns an ancestor": {edit: func(f fakeFS) {
			f["/node"] = dir(0o700, harnessUID, harnessGID)
		}, want: ErrSameIdentity},
		"harness owns a bundle below an unreachable directory": {edit: func(f fakeFS) {
			f["/node/creds/lane.seal"] = file(0o600, harnessUID, harnessGID)
		}, want: ErrSameIdentity},
		"bundle readable below an enterable directory is found at depth": {edit: func(f fakeFS) {
			f["/node"] = dir(0o755, nodeUID, nodeGID)
			f["/node/creds"] = dir(0o700, nodeUID, nodeGID)
			f["/node/creds/deeper"] = dir(0o700, nodeUID, nodeGID)
			f["/node/creds/deeper/x.seal"] = file(0o644, nodeUID, nodeGID)
		}, want: ErrStoreReadable},
	}
	for name, tc := range cases {
		fsys := goodStore()
		tc.edit(fsys)
		err := Check(cfgFor(t, fsys, tc.mod))
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
}

func TestCheckAllowsWhatTheHarnessCannotReach(t *testing.T) {
	cases := map[string]func(fakeFS){
		"readable file behind a private directory": func(f fakeFS) { f["/node/key"] = file(0o644, nodeUID, nodeGID) },
		"group readable for a group the harness is not in": func(f fakeFS) {
			f["/node"] = dir(0o750, nodeUID, nodeGID)
			f["/node/key"] = file(0o640, nodeUID, nodeGID)
		},
		"nothing exists yet": func(f fakeFS) {
			delete(f, "/node/key")
			delete(f, "/node/creds")
			delete(f, "/node/creds/lane.seal")
		},
	}
	for name, edit := range cases {
		fsys := goodStore()
		edit(fsys)
		if err := Check(cfgFor(t, fsys, nil)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCheckFailsClosedWhenItCannotInspect(t *testing.T) {
	broken := goodStore()
	badStat := func(c *IdentityConfig) {
		c.Stat = func(p string) (FileInfo, error) {
			if p == "/node/creds" {
				return FileInfo{}, errors.New("EIO")
			}
			return broken.stat(p)
		}
	}
	if err := Check(cfgFor(t, broken, badStat)); !errors.Is(err, ErrStoreUnverifiable) {
		t.Errorf("stat error: %v", err)
	}
	if err := Check(cfgFor(t, broken, func(c *IdentityConfig) { c.ReadDir = func(string) ([]string, error) { return nil, errors.New("EIO") } })); !errors.Is(err, ErrStoreUnverifiable) {
		t.Errorf("readdir error: %v", err)
	}
	if err := Check(cfgFor(t, broken, func(c *IdentityConfig) { c.Resolve = func(string) (string, error) { return "", errors.New("loop") } })); !errors.Is(err, ErrStoreUnverifiable) {
		t.Errorf("resolve error: %v", err)
	}
	if err := Check(cfgFor(t, broken, func(c *IdentityConfig) { c.Paths = nil })); !errors.Is(err, ErrStoreUnverifiable) {
		t.Errorf("no paths: %v", err)
	}
	if err := Check(cfgFor(t, broken, func(c *IdentityConfig) { c.Paths = []string{"node/key"} })); !errors.Is(err, ErrStoreUnverifiable) {
		t.Errorf("relative path: %v", err)
	}
	flood := goodStore()
	for i := 0; i < maxEntries+5; i++ {
		flood["/node/creds/f"+strings.Repeat("x", 1)+string(rune('a'+i%26))+string(rune('a'+(i/26)%26))+string(rune('a'+(i/676)%26))+string(rune('a'+(i/17576)%26))] = file(0o600, nodeUID, nodeGID)
	}
	if err := Check(cfgFor(t, flood, nil)); !errors.Is(err, ErrStoreUnverifiable) {
		t.Errorf("flood: %v", err)
	}
}

// TestCheckOnTheRealFilesystem uses real stat on a real directory with a uid no
// account on this machine has. It proves the default stat reads owner and mode,
// and that a process cannot be its own harness. It creates no user.
func TestCheckOnTheRealFilesystem(t *testing.T) {
	base := t.TempDir()
	store := filepath.Join(base, "store")
	if err := os.Mkdir(store, 0o700); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(store, "k")
	if err := os.WriteFile(key, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	const stranger = 4242424
	cfg := IdentityConfig{HarnessUID: stranger, HarnessGIDs: []int{stranger}, Paths: []string{store}}
	// Make every ancestor enterable so the file mode, not the path, decides.
	for p := store; p != "/" && p != filepath.Dir(os.TempDir()); p = filepath.Dir(p) {
		if st, err := os.Stat(p); err == nil && st.Mode().Perm()&0o001 == 0 {
			if os.Chmod(p, st.Mode().Perm()|0o755) != nil {
				t.Skip("cannot make the ancestors enterable here")
			}
		}
	}
	if err := os.Chmod(store, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Check(cfg); err != nil {
		t.Fatalf("a private store was refused: %v", err)
	}
	if err := os.Chmod(store, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(key, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Check(cfg); !errors.Is(err, ErrStoreReadable) {
		t.Fatalf("a readable store was allowed: %v", err)
	}
	self := IdentityConfig{HarnessUID: os.Getuid(), Paths: []string{store}}
	if os.Getuid() != 0 {
		if err := Check(self); !errors.Is(err, ErrSameIdentity) {
			t.Fatalf("the process as its own harness: %v", err)
		}
	}
}
