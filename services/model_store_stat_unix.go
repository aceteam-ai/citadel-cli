//go:build !windows

package services

import (
	"fmt"
	"os"
	"syscall"
)

// defaultStatStoreDir reports a store root's permission bits and owner. POSIX
// hosts have both, so ownership and world-writability are decidable.
func defaultStatStoreDir(path string) (storeDirStat, error) {
	info, err := os.Stat(path)
	if err != nil {
		return storeDirStat{}, err
	}
	if !info.IsDir() {
		return storeDirStat{}, fmt.Errorf("%s is not a directory", path)
	}
	st := storeDirStat{Perm: info.Mode().Perm(), Sticky: info.Mode()&os.ModeSticky != 0, PermsKnown: true}
	if sys, ok := info.Sys().(*syscall.Stat_t); ok {
		st.UID = int(sys.Uid)
		st.OwnerKnown = true
		st.GID = int(sys.Gid)
		st.GroupKnown = true
	}
	return st, nil
}
