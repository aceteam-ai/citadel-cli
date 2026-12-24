//go:build windows

package update

import (
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// setDefaultOwner sets this process token's default owner (TOKEN_OWNER) and
// reports whether it took effect.
func setDefaultOwner(sid *windows.SID) bool {
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY|windows.TOKEN_ADJUST_DEFAULT, &token); err != nil {
		return false
	}
	defer token.Close()
	owner := struct{ Owner *windows.SID }{Owner: sid}
	return windows.SetTokenInformation(token, windows.TokenOwner, (*byte)(unsafe.Pointer(&owner)), uint32(unsafe.Sizeof(owner))) == nil
}

// A per-user install under %LOCALAPPDATA% whose executable owner is the worker
// user is self-updating, even when the token's default owner for new files is
// BUILTIN\Administrators (an elevated administrator). Before the fix the probe
// stage inherited that default owner, the owner check failed and the install
// was reported as "unknown".
func TestSelfUpdateCapabilityPerUserInstallOwnerEqualsWorker(t *testing.T) {
	isolateState(t)
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(os.Getenv("LOCALAPPDATA"), "Citadel-"+filepath.Base(t.TempDir()))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	destination := filepath.Join(dir, "citadel.exe")
	if err := os.WriteFile(destination, []byte("synthetic installed bytes"), 0o755); err != nil {
		t.Fatal(err)
	}
	ensureFixtureOwnedByCurrentUser(t, destination)

	cases := []struct {
		name  string
		owner string
	}{
		{"default owner is the user", ""},
		{"default owner is Administrators", "S-1-5-32-544"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.owner != "" {
				admins, err := windows.StringToSid(tc.owner)
				if err != nil {
					t.Fatal(err)
				}
				if !setDefaultOwner(admins) {
					t.Skip("token cannot default new files to Administrators (not elevated)")
				}
				t.Cleanup(func() { setDefaultOwner(user.User.Sid) })
			}
			capability := inspectSelfUpdatePath(destination)
			if capability.BinaryOwner != user.User.Sid.String() || capability.WorkerUser != user.User.Sid.String() {
				t.Fatalf("unexpected identities: %+v", capability)
			}
			if capability.State != SelfUpdateAvailable {
				t.Fatalf("per-user install owned by the worker was not self-updating: %+v", capability)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 1 || entries[0].Name() != "citadel.exe" {
				t.Fatalf("probe left a stage or provisioned a lock: %v %v", entries, err)
			}
		})
	}
}
