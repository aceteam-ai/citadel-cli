//go:build linux || darwin

package harnessdriver

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func privateProfileFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "harness.yaml"), profileFixture(t), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestPrivateProfilesReadOwnedFileWithoutChangingIt(t *testing.T) {
	dir := privateProfileFixture(t)
	path := filepath.Join(dir, "harness.yaml")
	before, _ := os.ReadFile(path)
	set, err := LoadPrivateProfiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	if profile, err := set.Lookup("fixture"); err != nil || profile.OSUser != "fixture-user" {
		t.Fatal("profile did not survive private read")
	}
	after, _ := os.ReadFile(path)
	info, _ := os.Stat(path)
	if string(before) != string(after) || info.Mode().Perm() != 0o600 {
		t.Fatal("reader changed the supplied file")
	}
}

func TestPrivateProfilesRefuseUnsupportedFileShapes(t *testing.T) {
	for _, shape := range []string{"missing", "public-file", "read-only-file", "public-dir", "special-mode", "symlink-file", "symlink-dir", "hardlink", "directory", "fifo", "oversize", "malformed"} {
		t.Run(shape, func(t *testing.T) {
			dir := privateProfileFixture(t)
			path := filepath.Join(dir, "harness.yaml")
			switch shape {
			case "missing":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			case "public-file":
				if err := os.Chmod(path, 0o644); err != nil {
					t.Fatal(err)
				}
			case "read-only-file":
				if err := os.Chmod(path, 0o400); err != nil {
					t.Fatal(err)
				}
			case "public-dir":
				if err := os.Chmod(dir, 0o750); err != nil {
					t.Fatal(err)
				}
			case "special-mode":
				if err := os.Chmod(path, 0o600|os.ModeSetuid); err != nil {
					t.Fatal(err)
				}
			case "symlink-file":
				other := privateProfileFixture(t)
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(other, "harness.yaml"), path); err != nil {
					t.Fatal(err)
				}
			case "symlink-dir":
				link := filepath.Join(t.TempDir(), "link")
				if err := os.Symlink(dir, link); err != nil {
					t.Fatal(err)
				}
				dir = link
			case "hardlink":
				if err := os.Link(path, filepath.Join(dir, "other")); err != nil {
					t.Fatal(err)
				}
			case "directory", "fifo":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if shape == "directory" {
					if err := os.Mkdir(path, 0o700); err != nil {
						t.Fatal(err)
					}
				} else if err := unix.Mkfifo(path, 0o600); err != nil {
					t.Fatal(err)
				}
			case "oversize":
				if err := os.WriteFile(path, []byte(strings.Repeat("x", MaxProfileDocumentBytes+1)), 0o600); err != nil {
					t.Fatal(err)
				}
			case "malformed":
				if err := os.WriteFile(path, []byte("version: [not-a-version]"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			started := time.Now()
			set, err := LoadPrivateProfiles(dir)
			if set != nil || (!errors.Is(err, ErrProfileFile) && !errors.Is(err, ErrProfiles)) {
				t.Fatal("invalid file returned profiles or an unbounded diagnostic")
			}
			if time.Since(started) > 5*time.Second {
				t.Fatal("special file read did not refuse promptly")
			}
		})
	}
}

func TestPrivateProfilesMissingDirectoryDoesNotCreateIt(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	if set, err := LoadPrivateProfiles(dir); set != nil || !errors.Is(err, ErrProfileFile) {
		t.Fatal("missing directory accepted")
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatal("reader created a directory")
	}
}

func TestPrivateProfilesDescriptorOwnerAndDirectoryAnchor(t *testing.T) {
	dir := privateProfileFixture(t)
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	uid := uint32(os.Geteuid())
	if set, err := loadPrivateProfilesAt(fd, uid+1); set != nil || !errors.Is(err, ErrProfileFile) {
		t.Fatal("foreign descriptor owner accepted")
	}
	if err := os.Rename(dir, filepath.Join(t.TempDir(), "moved")); err != nil {
		t.Fatal(err)
	}
	// Replace the original path with a different, equally private valid file.
	// The already opened descriptor must continue using its original directory.
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw := strings.Replace(string(profileFixture(t)), "name: fixture", "name: replacement", 1)
	if err := os.WriteFile(filepath.Join(dir, "harness.yaml"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	set, err := loadPrivateProfilesAt(fd, uid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := set.Lookup("fixture"); err != nil {
		t.Fatal("directory pathname replacement redirected read")
	}
	if _, err := set.Lookup("replacement"); !errors.Is(err, ErrProfileUnknown) {
		t.Fatal("replacement configuration was read")
	}
}

func TestPrivateProfilesMetadataRulesAndRedactedErrors(t *testing.T) {
	uid := uint32(os.Geteuid())
	valid := unix.Stat_t{Uid: uid, Mode: unix.S_IFREG | 0o600, Nlink: 1, Size: 100}
	if !profileFileStat(&valid, uid, false) {
		t.Fatal("valid metadata refused")
	}
	for _, field := range []string{"owner", "links", "empty", "large", "mode", "kind"} {
		st := valid
		switch field {
		case "owner":
			st.Uid++
		case "links":
			st.Nlink = 2
		case "empty":
			st.Size = 0
		case "large":
			st.Size = MaxProfileDocumentBytes + 1
		case "mode":
			st.Mode |= 0o040
		case "kind":
			st.Mode = unix.S_IFIFO | 0o600
		}
		if profileFileStat(&st, uid, false) {
			t.Fatal("unsafe metadata accepted:", field)
		}
	}
	for _, path := range []string{"", ".", "relative", string(filepath.Separator), filepath.Join(t.TempDir(), "sensitive-marker"), t.TempDir() + "/../marker"} {
		if set, err := LoadPrivateProfiles(path); set != nil || err != ErrProfileFile || strings.Contains(err.Error(), "marker") {
			t.Fatal("invalid directory returned profiles or path diagnostics")
		}
	}
}
