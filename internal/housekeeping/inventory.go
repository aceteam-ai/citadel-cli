package housekeeping

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"time"
)

var (
	ErrTreeInput       = errors.New("housekeeping_tree_input_invalid")
	ErrTreeLimit       = errors.New("housekeeping_tree_limit")
	ErrTreeRead        = errors.New("housekeeping_tree_read_failed")
	ErrTreeUnsupported = errors.New("housekeeping_tree_entry_unsupported")
	ErrTreeCanceled    = errors.New("housekeeping_tree_canceled")
)

// treeReadError says which read failed, on which quoted root-relative path,
// and at what depth (#2470), so sibling failures are distinguishable without
// retaining the caller's absolute root or any file contents. errors.Is matches
// ErrTreeRead.
type treeReadError struct {
	stage string
	path  string
	depth int
}

func (e treeReadError) Error() string {
	return fmt.Sprintf("%s: %s %q at depth %d", ErrTreeRead.Error(), e.stage, e.path, e.depth)
}

func (e treeReadError) Is(target error) bool { return target == ErrTreeRead }

func treeRead(stage, path string, depth int) error {
	if path == "" {
		path = "."
	}
	return treeReadError{stage: stage, path: path, depth: depth}
}

// TreeLimits are mandatory. They bound retained directory entries, traversal
// depth and aggregate work, not the duration of an individual filesystem call.
type TreeLimits struct {
	MaxEntries int
	MaxDepth   int
}

// TreeInventory contains logical metadata only. It is neither an atomic
// snapshot nor evidence of ownership, mount isolation or safe cleanup. Hard
// links and sparse files make LogicalBytes different from reclaimable space.
type TreeInventory struct {
	Entries       uint64    `json:"entries"`
	RegularFiles  uint64    `json:"regular_files"`
	LogicalBytes  uint64    `json:"logical_bytes"`
	NewestEntryAt time.Time `json:"newest_entry_at"`
	AgedFiles     *uint64   `json:"aged_files,omitempty"`
	AgedBytes     *uint64   `json:"aged_bytes,omitempty"`
}

// Observation deliberately does not establish free space, open-handle, in-use
// or Git state. Passing it straight to Plan always skips cleanup candidates.
// observedAt is a caller assertion, not a verified collection timestamp.
func (t TreeInventory) Observation(observedAt time.Time) Observation {
	observation := Observation{
		ObservedAt: observedAt, NewestEntryAt: t.NewestEntryAt,
		EstimatedBytes: t.LogicalBytes, OpenHandles: Unknown, InUse: Unknown,
		WorktreeClean: Unknown, FullyPushed: Unknown,
	}
	if t.AgedFiles != nil && t.AgedBytes != nil {
		files, bytes := *t.AgedFiles, *t.AgedBytes
		observation.AgeEligibleFiles = &files
		observation.AgeEligibleBytes = &bytes
	}
	return observation
}

// InspectTree inspects only a caller-opened root. It opens directories, never
// file contents, and never writes or removes entries. It retains no entry
// names or paths in the result. A read error names only the quoted
// root-relative path of the failing entry, never the caller's absolute root.
// The caller retains ownership of root.
//
// Symlinks and non-regular entries are refused when observed. Directory identity
// is checked after opening, but this is not a race-free safety proof. os.Root
// can cross mounts; this inspector refuses observed device changes, but cannot
// prove the absence of same-device bind mounts or concurrent remounts. An
// approved caller must establish ownership and mount boundaries before any
// future native integration. The explicit-root CLI plan is the only caller.
// There is no default root discovery, cleanup caller or deletion path.
func InspectTree(ctx context.Context, root *os.Root, limits TreeLimits) (TreeInventory, error) {
	return inspectTree(ctx, root, limits, time.Time{})
}

// InspectAgedTree counts regular files whose modification time is no later
// than cutoff. Directory times and file ages do not prove a file is unused,
// handle-free or safe to remove. This is read-only metadata evidence.
func InspectAgedTree(ctx context.Context, root *os.Root, limits TreeLimits, cutoff time.Time) (TreeInventory, error) {
	if cutoff.IsZero() {
		return TreeInventory{}, ErrTreeInput
	}
	return inspectTree(ctx, root, limits, cutoff)
}

type agedCounts struct {
	files uint64
	bytes uint64
}

func inspectTree(ctx context.Context, root *os.Root, limits TreeLimits, cutoff time.Time) (TreeInventory, error) {
	if ctx == nil || root == nil || limits.MaxEntries < 1 || limits.MaxEntries > 1_000_000 || limits.MaxDepth < 1 || limits.MaxDepth > 64 {
		return TreeInventory{}, ErrTreeInput
	}
	var result TreeInventory
	var ages *agedCounts
	if !cutoff.IsZero() {
		ages = &agedCounts{}
	}
	if ctx.Err() != nil {
		return TreeInventory{}, ErrTreeCanceled
	}
	rootInfo, err := root.Stat(".")
	if err != nil || !rootInfo.IsDir() {
		return TreeInventory{}, treeRead("stat_root", ".", 0)
	}
	if err := inspectDirectory(ctx, root, rootInfo, limits, ".", 0, &result, cutoff, ages); err != nil {
		return TreeInventory{}, err
	}
	if ages != nil {
		result.AgedFiles = &ages.files
		result.AgedBytes = &ages.bytes
	}
	return result, nil
}

func inspectDirectory(ctx context.Context, root *os.Root, rootInfo os.FileInfo, limits TreeLimits, rel string, depth int, result *TreeInventory, cutoff time.Time, ages *agedCounts) (err error) {
	if ctx.Err() != nil {
		return ErrTreeCanceled
	}
	info, err := root.Stat(".")
	if err != nil || !info.IsDir() {
		return treeRead("stat_directory", rel, depth)
	}
	if !sameFilesystem(rootInfo, info) {
		return ErrTreeUnsupported
	}
	if info.ModTime().After(result.NewestEntryAt) {
		result.NewestEntryAt = info.ModTime().UTC()
	}
	dir, err := root.Open(".")
	if err != nil {
		return treeRead("open_directory", rel, depth)
	}
	defer func() {
		if closeErr := dir.Close(); err == nil && closeErr != nil {
			err = treeRead("close_directory", rel, depth)
		}
	}()
	for {
		if ctx.Err() != nil {
			return ErrTreeCanceled
		}
		entries, readErr := dir.ReadDir(64)
		if readErr != nil && readErr != io.EOF {
			return treeRead("read_directory", rel, depth)
		}
		for _, entry := range entries {
			if ctx.Err() != nil {
				return ErrTreeCanceled
			}
			if result.Entries >= uint64(limits.MaxEntries) {
				return ErrTreeLimit
			}
			entryPath := filepath.Join(rel, entry.Name())
			info, statErr := root.Lstat(entry.Name())
			if statErr != nil {
				return treeRead("lstat_entry", entryPath, depth)
			}
			if info.Mode()&os.ModeSymlink != 0 || (!info.IsDir() && !info.Mode().IsRegular()) {
				return ErrTreeUnsupported
			}
			if !sameFilesystem(rootInfo, info) {
				return ErrTreeUnsupported
			}
			result.Entries++
			if info.ModTime().After(result.NewestEntryAt) {
				result.NewestEntryAt = info.ModTime().UTC()
			}
			if info.IsDir() {
				if depth >= limits.MaxDepth {
					return ErrTreeLimit
				}
				child, openErr := root.OpenRoot(entry.Name())
				if openErr != nil {
					return treeRead("open_child", entryPath, depth)
				}
				opened, statErr := child.Stat(".")
				var walkErr error
				if statErr != nil || !os.SameFile(info, opened) {
					walkErr = treeRead("verify_child", entryPath, depth)
				} else if !sameFilesystem(rootInfo, opened) {
					walkErr = ErrTreeUnsupported
				} else {
					walkErr = inspectDirectory(ctx, child, rootInfo, limits, entryPath, depth+1, result, cutoff, ages)
				}
				closeErr := child.Close()
				if walkErr != nil {
					return walkErr
				}
				if closeErr != nil {
					return treeRead("close_child", entryPath, depth)
				}
			} else {
				if info.Size() < 0 || uint64(info.Size()) > math.MaxUint64-result.LogicalBytes {
					return ErrTreeLimit
				}
				result.RegularFiles++
				result.LogicalBytes += uint64(info.Size())
				if ages != nil && !info.ModTime().After(cutoff) {
					ages.files++
					ages.bytes += uint64(info.Size())
				}
			}
		}
		if readErr == io.EOF {
			return nil
		}
	}
}
