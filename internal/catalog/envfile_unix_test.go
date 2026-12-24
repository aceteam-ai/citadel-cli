//go:build !windows

package catalog

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func envMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func noTempLeft(t *testing.T, dir string) {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
}

func TestWriteEnvFileNewFileIsPrivate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "m.env")
	if err := writeEnvFile(path, map[string]string{"B": "2", "A": "1"}); err != nil {
		t.Fatal(err)
	}
	if m := envMode(t, path); m != 0o600 {
		t.Fatalf("mode = %v, want 0600", m)
	}
	if got := mustRead(t, path); got != "A=1\nB=2\n" {
		t.Fatalf("content = %q", got)
	}
	noTempLeft(t, dir)
}

func TestWriteEnvFileExistingBroadModeIsReplacedPrivately(t *testing.T) {
	for _, mode := range []os.FileMode{0o644, 0o600} {
		dir := t.TempDir()
		path := filepath.Join(dir, "m.env")
		if err := os.WriteFile(path, []byte("OLD=1\n"), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		// Hold the old inode open: the new secret must never be written into it.
		old, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeEnvFile(path, map[string]string{"SECRET": "s3"}); err != nil {
			t.Fatal(err)
		}
		if m := envMode(t, path); m != 0o600 {
			t.Fatalf("from %v: mode = %v, want 0600", mode, m)
		}
		if got := mustRead(t, path); got != "SECRET=s3\n" {
			t.Fatalf("content = %q", got)
		}
		buf := make([]byte, 64)
		n, _ := old.Read(buf)
		_ = old.Close()
		if string(buf[:n]) != "OLD=1\n" {
			t.Fatalf("old inode was rewritten: %q", buf[:n])
		}
		noTempLeft(t, dir)
	}
}

func TestWriteEnvFileKeepsGeneratedSecretFromBroadFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nvr.env")
	if err := os.WriteFile(path, []byte("TOKEN=keepme\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	vars := []ConfigVar{{Name: "TOKEN", Generate: GenerateSecret}, {Name: "PORT", Default: "1"}}
	vals, err := resolveConfig(vars, nil, readEnvFile(path), false)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeEnvFile(path, vals); err != nil {
		t.Fatal(err)
	}
	got := readEnvFile(path)
	if got["TOKEN"] != "keepme" || got["PORT"] != "1" || len(got) != 2 {
		t.Fatalf("roundtrip = %v", got)
	}
	if m := envMode(t, path); m != 0o600 {
		t.Fatalf("mode = %v", m)
	}
}

func TestWriteEnvFileDeterministic(t *testing.T) {
	dir := t.TempDir()
	vals := map[string]string{"Z": "z", "A": "a=b", "M": ""}
	var first string
	for i := 0; i < 5; i++ {
		path := filepath.Join(dir, "d.env")
		if err := writeEnvFile(path, vals); err != nil {
			t.Fatal(err)
		}
		got := mustRead(t, path)
		if i == 0 {
			first = got
		} else if got != first {
			t.Fatalf("non-deterministic: %q vs %q", got, first)
		}
	}
	if first != "A=a=b\nM=\nZ=z\n" {
		t.Fatalf("content = %q", first)
	}
	rt := readEnvFile(filepath.Join(dir, "d.env"))
	if rt["A"] != "a=b" || rt["Z"] != "z" {
		t.Fatalf("roundtrip = %v", rt)
	}
}

func TestWriteEnvFileRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "elsewhere")
	if err := os.WriteFile(target, []byte("KEEP=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "m.env")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	err := writeEnvFile(path, map[string]string{"SECRET": "x"})
	if !errors.Is(err, errEnvFileRefused) {
		t.Fatalf("err = %v, want refusal", err)
	}
	if got := mustRead(t, target); got != "KEEP=1\n" {
		t.Fatalf("target changed: %q", got)
	}
	if fi, _ := os.Lstat(path); fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("symlink was replaced")
	}
	noTempLeft(t, dir)
}

func TestWriteEnvFileRefusesHardlink(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "m.env")
	if err := os.WriteFile(path, []byte("KEEP=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, filepath.Join(dir, "other")); err != nil {
		t.Skipf("hard links unsupported: %v", err)
	}
	err := writeEnvFile(path, map[string]string{"SECRET": "x"})
	if !errors.Is(err, errEnvFileRefused) {
		t.Fatalf("err = %v, want refusal", err)
	}
	if got := mustRead(t, path); got != "KEEP=1\n" {
		t.Fatalf("content changed: %q", got)
	}
	noTempLeft(t, dir)
}

func TestWriteEnvFileRefusesNonRegular(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "m.env")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeEnvFile(path, map[string]string{"SECRET": "x"}); !errors.Is(err, errEnvFileRefused) {
		t.Fatalf("err = %v, want refusal", err)
	}
	noTempLeft(t, dir)
}

func TestWriteEnvFileFailedPublicationLeavesOriginal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "m.env")
	if err := os.WriteFile(path, []byte("OLD=secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	orig := envFileRename
	envFileRename = func(string, string) error { return errors.New("boom") }
	t.Cleanup(func() { envFileRename = orig })

	if err := writeEnvFile(path, map[string]string{"NEW": "x"}); err == nil {
		t.Fatal("expected error")
	}
	if got := mustRead(t, path); got != "OLD=secret\n" {
		t.Fatalf("original changed: %q", got)
	}
	noTempLeft(t, dir)
}
