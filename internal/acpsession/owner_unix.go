//go:build unix

package acpsession

import (
	"os"
	"syscall"
)

func ownedByCurrentUser(st os.FileInfo) bool {
	uid, ok := ownerUID(st)
	return ok && uid == os.Geteuid()
}

// ownerUID is the numeric owner of a file, when the platform reports one.
func ownerUID(st os.FileInfo) (int, bool) {
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(sys.Uid), true
}

// groupGID is the numeric group of a file, when the platform reports one.
func groupGID(st os.FileInfo) (int, bool) {
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(sys.Gid), true
}

// openDirNoFollow opens path as a directory without following a final symlink.
func openDirNoFollow(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}
