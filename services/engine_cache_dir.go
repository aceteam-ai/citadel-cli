package services

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// ErrEngineCacheDirNotWritable reports a default engine cache directory the
// user running Citadel cannot write, typically one the container runtime
// created as root because it did not exist when the engine first started
// (citadel-cli#682).
var ErrEngineCacheDirNotWritable = errors.New("engine cache directory is not writable")

// EnsureEngineCacheDir creates the default host cache directory an engine's
// compose file bind-mounts (base joined with EngineCacheDirs[engine].Dir)
// before the container runtime can. Docker creates a missing bind source as
// root, after which the node user can never stage a model there; creating it
// first leaves it owned by the user running Citadel, mode 0755.
//
// It returns the directory, or "" with no error for an engine that has no
// entry in EngineCacheDirs or an empty base. An existing directory is left
// exactly as it is (its owner and mode are not changed); a non-directory at
// the path is an error.
func EnsureEngineCacheDir(base, engine string) (string, error) {
	cache, ok := EngineCacheDirs[engine]
	if !ok || base == "" {
		return "", nil
	}
	dir := filepath.Join(base, cache.Dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return dir, fmt.Errorf("create cache directory %s for %s: %w", dir, engine, err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return dir, err
	}
	if !info.IsDir() {
		return dir, fmt.Errorf("cache path %s for %s is not a directory", dir, engine)
	}
	return dir, nil
}

// CheckEngineCacheDirWritable refuses a default engine cache directory that
// exists but that this process cannot write into: owned by another user (when
// Citadel is not root), or missing the owner's write or search bit. A missing
// directory passes, since the downloader creates it as the current user. On a
// platform that reports no owner or mode (Windows) it passes, and the
// download reports its own error.
//
// It reads metadata only and writes nothing, so it is safe to call on the
// real default directory.
func CheckEngineCacheDirWritable(dir string) error {
	if dir == "" {
		return nil
	}
	if _, err := os.Lstat(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("%w: cannot inspect %s: %v", ErrEngineCacheDirNotWritable, dir, err)
	}
	st, err := statStoreDir(dir)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrEngineCacheDirNotWritable, err)
	}
	uid := processUID()
	if uid == 0 || !st.OwnerKnown {
		return nil
	}
	if st.UID != uid {
		return fmt.Errorf("%w: %s is owned by uid %d, not the uid Citadel runs as (%d); it was probably created by the container runtime. Make it owned by that user (for example `sudo chown -R \"$(id -u):$(id -g)\" %s`) or configure a model_store",
			ErrEngineCacheDirNotWritable, dir, st.UID, uid, dir)
	}
	if st.PermsKnown && st.Perm&0o300 != 0o300 {
		return fmt.Errorf("%w: %s has mode %04o; its owner needs write and search permission (for example `chmod u+wx %s`)",
			ErrEngineCacheDirNotWritable, dir, st.Perm, dir)
	}
	return nil
}
