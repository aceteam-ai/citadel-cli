//go:build linux || darwin

package harnessdriver

import (
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func loadPrivateProfiles(directory string) (*ProfileSet, error) {
	raw, err := readPrivateLeaf(directory, "harness.yaml")
	if err != nil {
		return nil, err
	}
	return ParseProfiles(raw)
}

// readPrivateLeaf reads one bare-named file from an owner-only directory under
// the same descriptor-anchored checks as the harness.yaml loader: absolute
// canonical directory, no symlink, mode 0700 directory and 0600 single-link
// regular file owned by the caller, bounded size, unchanged across the read.
func readPrivateLeaf(directory, leaf string) ([]byte, error) {
	if !filepath.IsAbs(directory) || filepath.Clean(directory) != directory || filepath.Dir(directory) == directory ||
		leaf == "" || leaf != filepath.Base(leaf) || leaf == "." || leaf == ".." {
		return nil, ErrProfileFile
	}
	fd, err := unix.Open(directory, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, ErrProfileFile
	}
	defer unix.Close(fd)
	return readLeafAt(fd, uint32(os.Geteuid()), leaf)
}

func profileFileStat(st *unix.Stat_t, uid uint32, directory bool) bool {
	if st.Uid != uid {
		return false
	}
	if directory {
		return st.Mode&unix.S_IFMT == unix.S_IFDIR && st.Mode&0o7777 == 0o700
	}
	return st.Mode&unix.S_IFMT == unix.S_IFREG && st.Mode&0o7777 == 0o600 && st.Nlink == 1 && st.Size > 0 && st.Size <= MaxProfileDocumentBytes
}

// The descriptor, not a second path lookup, anchors the fixed leaf acquisition.
// Intermediate directory selection and the calling process's identity remain
// the future authorized caller's responsibility; this proves neither.
func loadPrivateProfilesAt(directoryFD int, uid uint32) (*ProfileSet, error) {
	raw, err := readLeafAt(directoryFD, uid, "harness.yaml")
	if err != nil {
		return nil, err
	}
	return ParseProfiles(raw)
}

func readLeafAt(directoryFD int, uid uint32, leaf string) ([]byte, error) {
	var dirStat unix.Stat_t
	if unix.Fstat(directoryFD, &dirStat) != nil || !profileFileStat(&dirStat, uid, true) {
		return nil, ErrProfileFile
	}
	fd, err := unix.Openat(directoryFD, leaf, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, ErrProfileFile
	}
	file := os.NewFile(uintptr(fd), leaf)
	defer file.Close()
	var before, after unix.Stat_t
	if unix.Fstat(fd, &before) != nil || !profileFileStat(&before, uid, false) {
		return nil, ErrProfileFile
	}
	raw, err := io.ReadAll(io.LimitReader(file, MaxProfileDocumentBytes+1))
	if err != nil || int64(len(raw)) != before.Size || len(raw) > MaxProfileDocumentBytes ||
		unix.Fstat(fd, &after) != nil || !profileFileStat(&after, uid, false) || after.Size != before.Size ||
		unix.Fstat(directoryFD, &dirStat) != nil || !profileFileStat(&dirStat, uid, true) {
		return nil, ErrProfileFile
	}
	return raw, nil
}
