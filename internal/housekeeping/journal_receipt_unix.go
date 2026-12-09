//go:build linux || darwin

package housekeeping

import (
	"os"

	"golang.org/x/sys/unix"
)

func openJournalReceipt(root *os.Root, name string) (*os.File, error) {
	entry, err := root.Lstat(name)
	if err != nil || !journalStatusPrivateFile(entry) || entry.Size() > 4096 {
		return nil, ErrJournalReceipt
	}
	f, err := root.OpenFile(name, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, ErrJournalIO
	}
	info, statErr := f.Stat()
	if statErr != nil || !journalStatusPrivateFile(info) || !os.SameFile(entry, info) || info.Size() > 4096 {
		_ = f.Close()
		return nil, ErrJournalReceipt
	}
	return f, nil
}
