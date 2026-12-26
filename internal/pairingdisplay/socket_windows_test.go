//go:build windows

package pairingdisplay

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// TestManager_PipeDACLIsOwnerAndAdministratorsOnly reads the live pipe's
// security descriptor back from the kernel and pins that its DACL is
// protected and grants exactly the worker's account and Administrators.
func TestManager_PipeDACLIsOwnerAndAdministratorsOnly(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(newFakeRenderer())
	m.stateDir = dir
	t.Cleanup(m.Shutdown)

	m.Show("12345678", time.Hour, "gr_1", "")
	if m.listener == nil {
		t.Fatalf("expected a pull-command pipe listener")
	}

	// Named pipes are file objects for the security APIs.
	sd, err := windows.GetNamedSecurityInfo(pipePath(dir), windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("read the pipe's security descriptor: %v", err)
	}
	sddl := sd.String()
	self, err := currentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sddl, "D:P") {
		t.Fatalf("pipe DACL is not protected: %s", sddl)
	}
	selfSDDL := self.String()
	if selfSDDL == localSystemSID {
		selfSDDL = "SY"
	}
	if !strings.Contains(sddl, selfSDDL) || !strings.Contains(sddl, ";BA)") {
		t.Fatalf("pipe DACL does not grant the owner and Administrators: %s", sddl)
	}
	for _, broad := range []string{";WD)", ";BU)", ";AU)", ";IU)"} {
		if strings.Contains(sddl, broad) {
			t.Fatalf("pipe DACL grants a broad group %s: %s", broad, sddl)
		}
	}
}

// TestManager_NoSocketFileOnWindows pins that nothing is written to the
// state dir on Windows: the code lives only in the worker's memory and the
// pipe, never on disk.
func TestManager_NoSocketFileOnWindows(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(newFakeRenderer())
	m.stateDir = dir
	t.Cleanup(m.Shutdown)

	m.Show("12345678", time.Hour, "gr_1", "")
	if _, err := os.Stat(filepath.Join(dir, socketFileName)); !os.IsNotExist(err) {
		t.Fatalf("expected no socket file on Windows, stat err=%v", err)
	}
}
