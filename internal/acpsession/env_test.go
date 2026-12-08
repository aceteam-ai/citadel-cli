//go:build unix

package acpsession

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestSanitizePathKeepsAbsoluteEntriesOnly(t *testing.T) {
	got := SanitizePath("/usr/bin::relative/bin:.:/bin:\x00/evil")
	if got != "/usr/bin:/bin" {
		t.Fatalf("PATH = %q", got)
	}
}

func TestIdentityValidate(t *testing.T) {
	home := t.TempDir()
	good := Identity{User: "u", Home: home, Path: "/usr/bin"}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	open := t.TempDir()
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(home, "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		// Not owned by the invoking user: the root directory.
		if (Identity{User: "u", Home: "/", Path: "/usr/bin"}).Validate() == nil {
			t.Error("a home owned by another user was accepted")
		}
	}
	bad := map[string]Identity{
		"world-writable home": {User: "u", Home: open, Path: "/usr/bin"},
		"home is a file":      {User: "u", Home: file, Path: "/usr/bin"},
		"relative home":       {User: "u", Home: "rel", Path: "/usr/bin"},
		"unclean home":        {User: "u", Home: home + "/../" + filepath.Base(home), Path: "/usr/bin"},
		"newline in user":     {User: "u\nX=1", Home: home, Path: "/usr/bin"},
		"equals in user":      {User: "a=b", Home: home, Path: "/usr/bin"},
		"no path":             {User: "u", Home: home},
	}
	for name, id := range bad {
		if id.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// ---- OpenDir / CheckDir ----

func mkdirMode(t *testing.T, p string, mode os.FileMode) {
	t.Helper()
	if err := os.Mkdir(p, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

func TestOpenDirResolvesSymlinksOnceAndChecksTheTarget(t *testing.T) {
	base := t.TempDir()
	good := filepath.Join(base, "good")
	mkdirMode(t, good, 0o700)
	link := filepath.Join(base, "link")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	d, err := OpenDir(link)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	want, _ := filepath.EvalSymlinks(good)
	if d.Path != want {
		t.Fatalf("Path = %q, want the resolved %q", d.Path, want)
	}
	// A symlink to a directory the user must not use is judged by its target.
	open := filepath.Join(base, "open")
	mkdirMode(t, open, 0o777)
	bad := filepath.Join(base, "badlink")
	if err := os.Symlink(open, bad); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenDir(bad); err == nil {
		t.Fatal("a symlink to a world-writable directory was accepted")
	}
}

func TestOpenDirChecksAncestors(t *testing.T) {
	base := t.TempDir()
	// A parent anyone can write (and rename entries in) is refused.
	open := filepath.Join(base, "open")
	mkdirMode(t, open, 0o777)
	child := filepath.Join(open, "child")
	mkdirMode(t, child, 0o700)
	if _, err := OpenDir(child); err == nil || !strings.Contains(err.Error(), "parent") {
		t.Fatalf("world-writable parent: err = %v", err)
	}
	// The same with the sticky bit is fine: others cannot rename our entry away.
	if err := os.Chmod(open, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	d, err := OpenDir(child)
	if err != nil {
		t.Fatalf("sticky parent: %v", err)
	}
	d.Close()
	// Group write by the user's own primary group is allowed (umask 002); a
	// directory writable by everyone is not, even as the target itself.
	own := filepath.Join(base, "own")
	mkdirMode(t, own, 0o775)
	if d, err := OpenDir(own); err != nil {
		t.Fatalf("own-group writable: %v", err)
	} else {
		d.Close()
	}
	if err := os.Chmod(own, 0o757); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenDir(own); err == nil {
		t.Fatal("a world-writable directory was accepted")
	}
}

type fakeStat struct {
	os.FileInfo
	mode os.FileMode
	gid  uint32
}

func (f fakeStat) Mode() os.FileMode { return f.mode }
func (f fakeStat) Sys() any          { return &syscall.Stat_t{Gid: f.gid} }

func TestGroupWriteOnlyCountsForTheUsersOwnGroup(t *testing.T) {
	own := uint32(os.Getegid())
	cases := []struct {
		name string
		st   fakeStat
		want bool
	}{
		{"private", fakeStat{mode: os.ModeDir | 0o700, gid: own + 1}, false},
		{"own group writable", fakeStat{mode: os.ModeDir | 0o775, gid: own}, false},
		{"other group writable", fakeStat{mode: os.ModeDir | 0o775, gid: own + 1}, true},
		{"world writable", fakeStat{mode: os.ModeDir | 0o707, gid: own}, true},
	}
	for _, c := range cases {
		if got := writableByOthers(c.st); got != c.want {
			t.Errorf("%s: writableByOthers = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestRecheckCatchesASwappedDirectoryOrParent(t *testing.T) {
	setup := func(t *testing.T) (root, dir string, d *Dir) {
		root = t.TempDir()
		a := filepath.Join(root, "a")
		mkdirMode(t, a, 0o700)
		dir = filepath.Join(a, "b")
		mkdirMode(t, dir, 0o700)
		d, err := OpenDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { d.Close() })
		if err := d.Recheck(); err != nil {
			t.Fatalf("control: %v", err)
		}
		return root, dir, d
	}
	t.Run("directory replaced", func(t *testing.T) {
		_, dir, d := setup(t)
		if err := os.Rename(dir, dir+".old"); err != nil {
			t.Fatal(err)
		}
		mkdirMode(t, dir, 0o700)
		if err := d.Recheck(); !errors.Is(err, ErrDirChanged) {
			t.Fatalf("Recheck = %v", err)
		}
	})
	t.Run("parent replaced", func(t *testing.T) {
		root, _, d := setup(t)
		a := filepath.Join(root, "a")
		if err := os.Rename(a, a+".old"); err != nil {
			t.Fatal(err)
		}
		mkdirMode(t, a, 0o700)
		mkdirMode(t, filepath.Join(a, "b"), 0o700)
		if err := d.Recheck(); !errors.Is(err, ErrDirChanged) {
			t.Fatalf("Recheck = %v", err)
		}
	})
	t.Run("replaced by a symlink", func(t *testing.T) {
		_, dir, d := setup(t)
		other := t.TempDir()
		if err := os.Rename(dir, dir+".old"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(other, dir); err != nil {
			t.Fatal(err)
		}
		if err := d.Recheck(); !errors.Is(err, ErrDirChanged) {
			t.Fatalf("Recheck = %v", err)
		}
	})
	t.Run("parent becomes writable by everyone", func(t *testing.T) {
		root, _, d := setup(t)
		if err := os.Chmod(filepath.Join(root, "a"), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := d.Recheck(); !errors.Is(err, ErrDirChanged) {
			t.Fatalf("Recheck = %v", err)
		}
	})
	t.Run("closed", func(t *testing.T) {
		_, _, d := setup(t)
		d.Close()
		if err := d.Recheck(); !errors.Is(err, ErrDirChanged) {
			t.Fatalf("Recheck = %v", err)
		}
	})
}
