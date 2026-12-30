package apps

import (
	"fmt"
	"time"
)

// The lock lives beside state.json and is never removed. Locking state.json
// itself would be ineffective because Save replaces it with an atomic rename.
func withStateFileLock(path string, fn func() error) error {
	f, err := openStateLock(path + ".lock")
	if err != nil {
		return fmt.Errorf("open app state lock: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("app state lock is not a regular file")
	}
	if err := f.Chmod(0o600); err != nil {
		return fmt.Errorf("secure app state lock: %w", err)
	}
	if err := lockStateFile(f, time.Now().Add(10*time.Second)); err != nil {
		return fmt.Errorf("acquire app state lock: %w", err)
	}
	defer unlockStateFile(f)
	return fn()
}
