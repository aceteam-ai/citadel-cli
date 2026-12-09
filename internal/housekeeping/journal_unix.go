//go:build linux || darwin

package housekeeping

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func lockJournal(root *os.Root) (*os.File, error) {
	dir, err := root.Stat(".")
	if err != nil || !dir.IsDir() || dir.Mode().Perm() != 0700 || !journalOwner(dir) {
		return nil, ErrJournalInput
	}
	if entry, err := root.Lstat("journal.lock"); err == nil {
		if !entry.Mode().IsRegular() || entry.Mode().Perm() != 0600 || !journalOwner(entry) {
			return nil, ErrJournalInput
		}
	} else if !os.IsNotExist(err) {
		return nil, ErrJournalIO
	}
	f, err := root.OpenFile("journal.lock", os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, ErrJournalIO
	}
	valid := false
	defer func() {
		if !valid {
			_ = f.Close()
		}
	}()
	opened, err := f.Stat()
	entry, linkErr := root.Lstat("journal.lock")
	if err != nil || linkErr != nil || !opened.Mode().IsRegular() || opened.Mode().Perm() != 0600 || !journalOwner(opened) || !os.SameFile(opened, entry) || entry.Mode()&os.ModeSymlink != 0 {
		return nil, ErrJournalInput
	}
	if stat, ok := opened.Sys().(*syscall.Stat_t); !ok || stat.Nlink != 1 {
		return nil, ErrJournalInput
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, ErrJournalBusy
	}
	valid = true
	return f, nil
}

func journalOwner(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid())
}
