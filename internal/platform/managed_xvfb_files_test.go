package platform

import (
	"os"
	"path/filepath"
	"testing"
)

func TestManagedXvfbFileCleanup(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		live, replaceLock, removeLock bool
		wantRemoved                   bool
	}{
		{name: "dead owner", wantRemoved: true},
		{name: "live owner", live: true},
		{name: "replaced lock", replaceLock: true},
		{name: "lock removed but socket remains", removeLock: true, wantRemoved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			lock := filepath.Join(dir, "lock")
			socket := filepath.Join(dir, "socket")
			if err := os.WriteFile(lock, []byte("314159\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(socket, nil, 0600); err != nil {
				t.Fatal(err)
			}
			rec, err := captureXvfbFiles(lock, socket)
			if err != nil {
				t.Fatal(err)
			}
			if tc.replaceLock {
				if err := os.Remove(lock); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(lock, []byte("314159\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.removeLock {
				if err := os.Remove(lock); err != nil {
					t.Fatal(err)
				}
			}
			cleanupOwnedXvfbFiles(rec, func(pid int) bool {
				if pid != 314159 {
					t.Fatalf("PID = %d", pid)
				}
				return tc.live
			})
			for _, path := range []string{lock, socket} {
				_, err := os.Stat(path)
				if tc.wantRemoved && !os.IsNotExist(err) {
					t.Fatalf("%s remains: %v", path, err)
				}
				if !tc.wantRemoved && err != nil {
					t.Fatalf("%s removed: %v", path, err)
				}
			}
		})
	}
}
