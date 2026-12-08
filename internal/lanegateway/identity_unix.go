//go:build !windows

package lanegateway

import (
	"os"
	"syscall"
)

func defaultStat(p string) (FileInfo, error) {
	fi, err := os.Lstat(p)
	if err != nil {
		return FileInfo{}, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return FileInfo{}, ErrIdentityUnsupport
	}
	return FileInfo{UID: int(st.Uid), GID: int(st.Gid), Mode: fi.Mode(), IsDir: fi.IsDir()}, nil
}
