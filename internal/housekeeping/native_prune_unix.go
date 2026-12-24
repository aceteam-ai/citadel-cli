//go:build linux || darwin

package housekeeping

import (
	"errors"
	"os"
)

var errNativePruneRoot = errors.New("housekeeping_native_prune_root_refused")

// checkNativePruneRoot admits only an existing, non-symlink directory owned by
// the effective user, so a run never prunes another account's store, whose
// contents are a store of kind and nothing else.
func checkNativePruneRoot(kind, path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return os.ErrNotExist
		}
		return errNativePruneRoot
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !journalOwner(info) {
		return errNativePruneRoot
	}
	if !looksLikeStore(kind, path) {
		return errNativePruneNotStore
	}
	return nil
}
