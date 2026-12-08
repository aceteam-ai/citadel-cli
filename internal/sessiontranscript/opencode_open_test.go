//go:build linux || darwin

package sessiontranscript

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func ocDir(f *ocFix) string { return filepath.Dir(f.path) }

func TestOpencodeOpensOnlyTheDatabase(t *testing.T) {
	f := newOcFix(t)
	f.turn(1, 1000, "user", "mine")
	// Credentials and config beside the database, and look-alike databases,
	// are unreadable: any attempt to open one fails.
	for _, rel := range []string{
		".local/share/opencode/auth.json",
		".local/share/opencode/mcp-auth.json",
		".local/share/opencode/opencode-dev.db",
		".config/opencode/opencode.json",
		".local/state/opencode/kv.json",
	} {
		p := filepath.Join(f.home, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(`{"access":"PLANTED-CRED"}`), 0); err != nil {
			t.Fatal(err)
		}
	}
	page, err := f.reader().Tail(ctxBG)
	if err != nil || len(page.Turns) != 1 {
		t.Fatalf("%v %+v", err, page)
	}
	raw, _ := json.Marshal(page)
	if strings.Contains(string(raw), "PLANTED-CRED") {
		t.Fatal("credential file content returned")
	}
	// With the database gone, the sibling files do not stand in for it.
	f.w.Close()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(f.path + suffix)
	}
	if _, err := OpenOpencode(f.home, os.Getuid(), ocSession); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing database: %v", err)
	}
}

func TestOpencodeRefusesLinksAndSwaps(t *testing.T) {
	t.Run("symlinked database", func(t *testing.T) {
		f := newOcFix(t)
		f.turn(1, 1000, "user", "x")
		f.w.Close()
		real := filepath.Join(f.home, "elsewhere.db")
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if _, err := os.Stat(f.path + suffix); err == nil {
				if err := os.Rename(f.path+suffix, real+suffix); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := os.Symlink(real, f.path); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenOpencode(f.home, os.Getuid(), ocSession); !errors.Is(err, ErrRefused) {
			t.Fatalf("symlinked database: %v", err)
		}
	})
	t.Run("symlinked data directory", func(t *testing.T) {
		f := newOcFix(t)
		f.turn(1, 1000, "user", "x")
		f.w.Close()
		moved := filepath.Join(f.home, "moved")
		if err := os.Rename(ocDir(f), moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(moved, ocDir(f)); err != nil {
			t.Fatal(err)
		}
		// Either way it fails closed and reads nothing.
		if d, err := OpenOpencode(f.home, os.Getuid(), ocSession); err == nil || (!errors.Is(err, ErrRefused) && !errors.Is(err, ErrUnavailable)) {
			if d != nil {
				d.Close()
			}
			t.Fatalf("symlinked directory: %v", err)
		}
	})
	t.Run("not a regular file", func(t *testing.T) {
		f := newOcFix(t)
		f.w.Close()
		for _, suffix := range []string{"", "-wal", "-shm"} {
			_ = os.Remove(f.path + suffix)
		}
		if err := os.Mkdir(f.path, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenOpencode(f.home, os.Getuid(), ocSession); !errors.Is(err, ErrRefused) {
			t.Fatalf("directory as database: %v", err)
		}
	})
	t.Run("replaced between the check and the open", func(t *testing.T) {
		f := newOcFix(t)
		f.turn(1, 1000, "user", "x")
		other := newOcFix(t)
		other.turn(1, 1000, "user", "planted")
		other.w.Close()
		beforeOpen = func() {
			_ = os.Rename(other.path, f.path)
		}
		defer func() { beforeOpen = nil }()
		if d, err := OpenOpencode(f.home, os.Getuid(), ocSession); !errors.Is(err, ErrRefused) {
			if d != nil {
				d.Close()
			}
			t.Fatalf("swapped database: %v", err)
		}
	})
	t.Run("home is not absolute", func(t *testing.T) {
		if _, err := OpenOpencode("relative/home", os.Getuid(), ocSession); !errors.Is(err, ErrUnavailable) {
			t.Fatal(err)
		}
	})
}

func TestOpencodeRefusesAFileOwnedByAnotherUser(t *testing.T) {
	f := newOcFix(t)
	// Ownership is judged against the uid the caller names. A uid that does
	// not own the files must not read them.
	if _, err := OpenOpencode(f.home, os.Getuid()+1, ocSession); err == nil {
		t.Fatal("opened a database the named uid does not own")
	}
}
