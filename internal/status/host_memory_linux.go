//go:build linux

package status

import (
	"io"
	"os"
	"time"
)

func nativeHostMemoryProbes() hostMemoryProbes {
	return hostMemoryProbes{read: readHostMemoryFile, now: time.Now, pageSize: os.Getpagesize()}
}

func readHostMemoryFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, hostMemoryReadLimit+1))
	if err != nil || len(raw) > hostMemoryReadLimit {
		return nil, errCapacityUnavailable
	}
	return raw, nil
}
