//go:build windows

package services

import (
	"fmt"
	"os"
)

// defaultStatStoreDir on Windows reports neither owner nor meaningful mode bits:
// os.Stat synthesizes 0777 for every directory, so a world-writable check would
// refuse everything and an owner comparison has no uid to use. Both are left
// unknown, which ResolveModelStore treats as "not provably ours": the store is
// refused unless the manifest allows a foreign owner, and then it is mounted
// read-only and never written. An ACL check is a tracked follow-up.
func defaultStatStoreDir(path string) (storeDirStat, error) {
	info, err := os.Stat(path)
	if err != nil {
		return storeDirStat{}, err
	}
	if !info.IsDir() {
		return storeDirStat{}, fmt.Errorf("%s is not a directory", path)
	}
	return storeDirStat{}, nil
}
