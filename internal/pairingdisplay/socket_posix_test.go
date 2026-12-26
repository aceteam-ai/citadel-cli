//go:build !windows

package pairingdisplay

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestManager_SocketFileModeIsOwnerOnly(t *testing.T) {
	// POSIX only: the 0600 permission bit is a real, kernel-enforced
	// access-control boundary here (see socket.go's package doc). Windows
	// creates no socket file; its boundary is the pipe DACL, pinned in
	// socket_windows_test.go.
	dir := t.TempDir()
	r := newFakeRenderer()
	m := NewManager(r)
	m.stateDir = dir
	t.Cleanup(m.Shutdown)

	m.Show("12345678", time.Hour, "gr_1", "")

	fi, err := os.Stat(filepath.Join(dir, socketFileName))
	if err != nil {
		t.Fatalf("expected the socket file to exist: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected socket file mode 0600, got %#o", perm)
	}
}

func TestManager_SocketFileRemovedAfterShutdown(t *testing.T) {
	dir := t.TempDir()
	r := newFakeRenderer()
	m := NewManager(r)
	m.stateDir = dir

	m.Show("12345678", time.Hour, "gr_1", "")
	m.Shutdown()

	if _, err := os.Stat(filepath.Join(dir, socketFileName)); !os.IsNotExist(err) {
		t.Fatalf("expected the socket file removed after Shutdown, stat err=%v", err)
	}
}
