//go:build linux

package jobs

import (
	"errors"
	"os"
	"regexp"
	"time"

	"golang.org/x/sys/unix"
)

var chunkStagingName = regexp.MustCompile(`^[0-9a-f]{64}$`)

// chunkStaging is one unfinished upload, held under an exclusive flock so two
// deliveries (or two worker processes) never write it at once.
type chunkStaging struct {
	*os.File
	dir  *os.File
	name string
}

func (s *chunkStaging) Close() error {
	_ = s.dir.Close()
	return s.File.Close()
}

func (s *chunkStaging) remove() { _ = unix.Unlinkat(int(s.dir.Fd()), s.name, 0) }

// openChunkStaging opens a staged upload without following links. Without
// create, a missing upload is os.ErrNotExist.
func openChunkStaging(root *os.Root, name string, create bool) (*chunkStaging, error) {
	dir, err := objectPullParent(root, fileWriteChunkDir+"/"+name, create)
	if err != nil {
		return nil, err
	}
	f, err := openLockedChunk(dir, name, 0)
	if errors.Is(err, os.ErrNotExist) && create {
		if sweepChunkStaging(dir) >= fileWriteChunkMaxUploads {
			err = errChunkTooManyUploads
		} else if f, err = openLockedChunk(dir, name, unix.O_CREAT|unix.O_EXCL); errors.Is(err, os.ErrExist) {
			err = errChunkUploadBusy
		}
	}
	if err != nil {
		dir.Close()
		return nil, err
	}
	return &chunkStaging{File: f, dir: dir, name: name}, nil
}

func openLockedChunk(dir *os.File, name string, flags int) (*os.File, error) {
	fd, err := unix.Openat(int(dir.Fd()), name, flags|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), "FILE_WRITE_CHUNK staging")
	var st unix.Stat_t
	if err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); errors.Is(err, unix.EWOULDBLOCK) {
		err = errChunkUploadBusy
	} else if err == nil {
		err = unix.Fstat(fd, &st)
	}
	if err == nil && st.Mode&unix.S_IFMT != unix.S_IFREG {
		err = os.ErrInvalid
	} else if err == nil && st.Nlink == 0 {
		err = errChunkUploadBusy // removed between open and lock
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// sweepChunkStaging removes uploads idle past fileWriteChunkStaleAfter and
// returns how many entries remain. An upload in use is locked, so it is kept.
func sweepChunkStaging(dir *os.File) int {
	names, _ := dir.Readdirnames(-1)
	left := len(names)
	for _, name := range names {
		if !chunkStagingName.MatchString(name) {
			continue
		}
		f, err := openLockedChunk(dir, name, 0)
		if err != nil {
			continue
		}
		if info, err := f.Stat(); err == nil && time.Since(info.ModTime()) > fileWriteChunkStaleAfter &&
			unix.Unlinkat(int(dir.Fd()), name, 0) == nil {
			left--
		}
		f.Close()
	}
	return left
}
