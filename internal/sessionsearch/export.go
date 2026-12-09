package sessionsearch

import "os"

// OwnerSupported reports whether file ownership checks can be made for uid on
// this platform. Other packages that read harness files share these checks so
// there is one implementation of the owner and symlink rules.
func OwnerSupported(uid int) bool { return ownerSupported(uid) }

// OpenOwned opens path below root. Every parent is pinned as an owned
// directory, symlinks are never followed, and the leaf must be an owned
// regular file (or directory when dir is set).
func OpenOwned(root *os.Root, path string, uid int, dir bool) (*os.File, error) {
	return openOwned(root, path, uid, dir)
}
