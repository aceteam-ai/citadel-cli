package storage

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/shirou/gopsutil/v3/disk"
)

// Bucket is one bucket of the posix backend, measured from the filesystem.
// Bytes and Objects are approximations: the sum of regular-file sizes and the
// count of regular files under the bucket directory, the same accounting the
// status bytes-used figure uses.
type Bucket struct {
	Name    string `json:"name"`
	Bytes   int64  `json:"bytes"`
	Objects int    `json:"objects"`
}

// ListBuckets returns the buckets under the posix backing dir, sorted by name.
// In the posix backend a bucket is a top-level, non-dotfile directory. A
// missing backing dir means no buckets yet, not an error. Symlinks are not
// followed, so a link planted in the data dir is neither a bucket nor counted.
func ListBuckets(dataDir string) ([]Bucket, error) {
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return []Bucket{}, nil
		}
		return nil, err
	}
	buckets := []Bucket{}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		b := Bucket{Name: e.Name()}
		_ = filepath.WalkDir(filepath.Join(dataDir, e.Name()), func(_ string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || !d.Type().IsRegular() {
				return nil // best-effort: skip unreadable entries, dirs and links
			}
			if info, ierr := d.Info(); ierr == nil {
				b.Bytes += info.Size()
				b.Objects++
			}
			return nil
		})
		buckets = append(buckets, b)
	}
	sort.Slice(buckets, func(i, j int) bool { return buckets[i].Name < buckets[j].Name })
	return buckets, nil
}

// Capacity is the filesystem holding the backing dir: its total size and the
// space still available to the gateway.
type Capacity struct {
	TotalBytes uint64 `json:"total_bytes"`
	FreeBytes  uint64 `json:"free_bytes"`
}

// diskUsage is the filesystem probe, a seam for tests.
var diskUsage = func(path string) (total, free uint64, err error) {
	u, err := disk.Usage(path)
	if err != nil {
		return 0, 0, err
	}
	return u.Total, u.Free, nil
}

// CapacityOf reports the capacity of the filesystem that holds dir. Before the
// first start the backing dir does not exist yet, so the nearest existing
// ancestor is measured: that is the filesystem the dir will be created on.
func CapacityOf(dir string) (Capacity, error) {
	p := filepath.Clean(dir)
	for {
		_, err := os.Stat(p)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return Capacity{}, err
		}
		parent := filepath.Dir(p)
		if parent == p {
			return Capacity{}, err
		}
		p = parent
	}
	total, free, err := diskUsage(p)
	if err != nil {
		return Capacity{}, err
	}
	return Capacity{TotalBytes: total, FreeBytes: free}, nil
}
