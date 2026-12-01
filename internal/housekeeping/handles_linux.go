//go:build linux

package housekeeping

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ObserveOpenHandles finds positive evidence of a process holding an entry in
// an explicitly selected root. A /proc scan is neither atomic nor an exclusion
// lock, so absence of an observed handle always remains Unknown. It must never
// be used to authorize deletion.
func ObserveOpenHandles(ctx context.Context, path string) State {
	if ctx == nil || ctx.Err() != nil || !filepath.IsAbs(path) {
		return Unknown
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return Unknown
	}
	root, err := filepath.EvalSymlinks(path)
	if err != nil {
		return Unknown
	}
	// Check our own descriptors first so a bounded scan can still report a
	// positive result on a busy host with many other processes.
	budget := 32768
	if observeProcessFDs(ctx, "/proc/self/fd", root, &budget) {
		return Yes
	}
	proc, err := os.Open("/proc")
	if err != nil {
		return Unknown
	}
	names, readErr := proc.Readdirnames(4096)
	_ = proc.Close()
	if readErr != nil && readErr != io.EOF {
		return Unknown
	}
	for _, name := range names {
		if ctx.Err() != nil || budget == 0 {
			break
		}
		if !decimalProcessID(name) {
			continue
		}
		if observeProcessFDs(ctx, filepath.Join("/proc", name, "fd"), root, &budget) {
			return Yes
		}
	}
	return Unknown
}

func decimalProcessID(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func observeProcessFDs(ctx context.Context, dir, root string, budget *int) bool {
	if ctx.Err() != nil || *budget == 0 {
		return false
	}
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	limit := 512
	if *budget < limit {
		limit = *budget
	}
	names, _ := f.Readdirnames(limit)
	_ = f.Close()
	for _, name := range names {
		if ctx.Err() != nil || *budget == 0 {
			return false
		}
		*budget -= 1
		if !decimalProcessID(name) {
			continue
		}
		link, err := os.Readlink(filepath.Join(dir, name))
		if err != nil || !filepath.IsAbs(link) {
			continue
		}
		rel, err := filepath.Rel(root, link)
		if err == nil && (rel == "." || (rel != ".." && !filepath.IsAbs(rel) &&
			!strings.HasPrefix(rel, ".."+string(filepath.Separator)))) {
			return true
		}
	}
	return false
}
