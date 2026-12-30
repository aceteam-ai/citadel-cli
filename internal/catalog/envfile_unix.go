//go:build !windows

package catalog

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// checkEnvFileOwnership refuses an existing env file that has more than one
// hard link or is owned by a uid other than this process's effective uid.
func checkEnvFileOwnership(fi fs.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("cannot read file ownership")
	}
	if st.Nlink > 1 {
		return fmt.Errorf("it has %d hard links", st.Nlink)
	}
	if uid := os.Geteuid(); int64(st.Uid) != int64(uid) {
		return fmt.Errorf("owned by uid %d, not %d", st.Uid, uid)
	}
	return nil
}
