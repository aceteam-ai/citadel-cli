//go:build linux || darwin

package housekeeping

import (
	"os"
	"syscall"
)

func journalStatusRoot(root *os.Root) error {
	info, err := root.Stat(".")
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 || !journalOwner(info) {
		return ErrJournalInput
	}
	return nil
}

func journalStatusPrivateFile(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.Mode().IsRegular() && info.Mode().Perm() == 0600 && journalOwner(info) && stat.Nlink == 1
}
