package storage

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func writeFile(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestListBuckets_CountsObjectsAndBytesPerBucket(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "zeta", "a.bin"), 10)
	writeFile(t, filepath.Join(dir, "alpha", "x", "y.bin"), 5)
	writeFile(t, filepath.Join(dir, "alpha", "z.bin"), 7)
	if err := os.MkdirAll(filepath.Join(dir, "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Not buckets: a dotfile dir (backend metadata) and a top-level file.
	writeFile(t, filepath.Join(dir, ".sgwtmp", "part"), 99)
	writeFile(t, filepath.Join(dir, "loose.txt"), 3)

	got, err := ListBuckets(dir)
	if err != nil {
		t.Fatalf("ListBuckets: %v", err)
	}
	want := []Bucket{
		{Name: "alpha", Bytes: 12, Objects: 2},
		{Name: "empty", Bytes: 0, Objects: 0},
		{Name: "zeta", Bytes: 10, Objects: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ListBuckets = %+v, want %+v", got, want)
	}
}

func TestListBuckets_DoesNotFollowSymlinks(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "secret.bin"), 1000)
	writeFile(t, filepath.Join(dir, "b", "real.bin"), 4)
	if err := os.Symlink(filepath.Join(outside, "secret.bin"), filepath.Join(dir, "b", "link.bin")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "linkbucket")); err != nil {
		t.Fatal(err)
	}

	got, err := ListBuckets(dir)
	if err != nil {
		t.Fatalf("ListBuckets: %v", err)
	}
	want := []Bucket{{Name: "b", Bytes: 4, Objects: 1}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ListBuckets = %+v, want %+v", got, want)
	}
}

func TestListBuckets_MissingDirIsEmpty(t *testing.T) {
	got, err := ListBuckets(filepath.Join(t.TempDir(), "never-started"))
	if err != nil {
		t.Fatalf("ListBuckets: %v", err)
	}
	if got == nil || len(got) != 0 {
		t.Fatalf("ListBuckets = %#v, want an empty non-nil list", got)
	}
}

func stubDiskUsage(t *testing.T, fn func(string) (uint64, uint64, error)) {
	t.Helper()
	orig := diskUsage
	diskUsage = fn
	t.Cleanup(func() { diskUsage = orig })
}

func TestCapacityOf_MeasuresNearestExistingAncestor(t *testing.T) {
	root := t.TempDir()
	var probed string
	stubDiskUsage(t, func(p string) (uint64, uint64, error) {
		probed = p
		return 1000, 400, nil
	})

	got, err := CapacityOf(filepath.Join(root, "storage", "data"))
	if err != nil {
		t.Fatalf("CapacityOf: %v", err)
	}
	if probed != root {
		t.Fatalf("probed %q, want the existing ancestor %q", probed, root)
	}
	if got != (Capacity{TotalBytes: 1000, FreeBytes: 400}) {
		t.Fatalf("CapacityOf = %+v", got)
	}
}

func TestCapacityOf_ProbeErrorIsReturned(t *testing.T) {
	boom := errors.New("statfs failed")
	stubDiskUsage(t, func(string) (uint64, uint64, error) { return 0, 0, boom })
	if _, err := CapacityOf(t.TempDir()); !errors.Is(err, boom) {
		t.Fatalf("CapacityOf err = %v, want %v", err, boom)
	}
}

func TestCapacityOf_RealFilesystem(t *testing.T) {
	c, err := CapacityOf(t.TempDir())
	if err != nil {
		t.Fatalf("CapacityOf: %v", err)
	}
	if c.TotalBytes == 0 || c.FreeBytes > c.TotalBytes {
		t.Fatalf("implausible capacity %+v", c)
	}
}
