package cmd

import (
	"bytes"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/localviewer"
)

// captureLog redirects the standard logger for one test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(prevOut); log.SetFlags(prevFlags) })
	return &buf
}

// TestSetupPageSharesCompute (citadel-cli#1932): the grant is off after a
// setup-page connect, the page turns it on only with the second confirmation,
// each change is one audit line, and nothing else changes.
func TestSetupPageSharesCompute(t *testing.T) {
	f := newSetupFixture(t)
	if code, _ := setupPermsSet(f, `{"confirm":true,"surface":"compute","enabled":true,"confirm_compute":true}`); code != http.StatusConflict {
		t.Fatalf("a change before connecting: %d", code)
	}
	if err := writeSetupPosture(f.nodeDir, f.meetingDir); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.connected = true
	f.mu.Unlock()
	if st := setupPerms(t, f); !st.Available || st.Compute {
		t.Fatalf("compute sharing must be off after connecting: %+v", st)
	}
	logs := captureLog(t)
	if code, _ := setupPermsSet(f, `{"confirm":true,"surface":"compute","enabled":true}`); code != http.StatusBadRequest {
		t.Fatalf("compute without the second confirmation: %d", code)
	}
	if p, _ := config.LoadPermissionsStrict(f.nodeDir); p.ShareCompute {
		t.Fatal("compute sharing turned on without the second confirmation")
	}
	if code, body := setupPermsSet(f, `{"confirm":true,"surface":"compute","enabled":true,"confirm_compute":true}`); code != http.StatusOK {
		t.Fatalf("compute on: %d %s", code, body)
	}
	p, err := config.LoadPermissionsStrict(f.nodeDir)
	if err != nil {
		t.Fatal(err)
	}
	if !p.ShareCompute || p.Files || p.Shell || p.Console || p.Desktop || p.Services || p.Provision || !p.CobrowsePublicOnly || p.SetupPosture == "" {
		t.Fatalf("the grant changed another setting: %+v", p)
	}
	if st := setupPerms(t, f); !st.Compute {
		t.Fatalf("the page does not show the grant: %+v", st)
	}
	if code, body := setupPermsSet(f, `{"confirm":true,"surface":"compute","enabled":false}`); code != http.StatusOK {
		t.Fatalf("compute off: %d %s", code, body)
	}
	if p, _ := config.LoadPermissionsStrict(f.nodeDir); p.ShareCompute {
		t.Fatal("revoking did not persist")
	}
	want := "[permission] audit compute=on actor=human via=setup_page\n[permission] audit compute=off actor=human via=setup_page\n"
	var got strings.Builder
	for _, line := range strings.SplitAfter(logs.String(), "\n") {
		if strings.HasPrefix(line, "[permission] audit") {
			got.WriteString(line)
		}
	}
	if got.String() != want {
		t.Fatalf("audit lines %q, want %q", got.String(), want)
	}
}

// TestShareComputeWritersAreStrictAndLocal: the CLI writer refuses a damaged
// file, a setup-posture retry turns the grant back off, and a whole-policy
// save from a stale snapshot neither grants nor revokes it.
func TestShareComputeWritersAreStrictAndLocal(t *testing.T) {
	bad := t.TempDir()
	body := []byte("setup_posture: cobrowse_only\nshare_compute: [\n")
	if err := os.WriteFile(filepath.Join(bad, "permissions.yaml"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := setNodeSurface(bad, localviewer.SurfaceCompute, true, "cli"); err == nil {
		t.Fatal("compute sharing was set over a damaged file")
	}
	if got, _ := os.ReadFile(filepath.Join(bad, "permissions.yaml")); !bytes.Equal(got, body) {
		t.Fatal("a damaged file was rewritten")
	}

	dir := t.TempDir()
	if err := writeSetupPosture(dir, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	stale, err := config.LoadPermissionsStrict(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := setNodeSurface(dir, localviewer.SurfaceCompute, true, "cli"); err != nil {
		t.Fatal(err)
	}
	// A Control Center modal opened before the grant must not revoke it ...
	if err := savePermissionsChecked(dir, stale); err != nil {
		t.Fatal(err)
	}
	if p, _ := config.LoadPermissionsStrict(dir); !p.ShareCompute {
		t.Fatal("a stale whole-policy save revoked the grant")
	}
	// ... and one holding a grant the human since revoked must not restore it.
	granted, _ := config.LoadPermissionsStrict(dir)
	if _, err := setNodeSurface(dir, localviewer.SurfaceCompute, false, "cli"); err != nil {
		t.Fatal(err)
	}
	if err := savePermissionsChecked(dir, granted); err != nil {
		t.Fatal(err)
	}
	if p, _ := config.LoadPermissionsStrict(dir); p.ShareCompute {
		t.Fatal("a stale whole-policy save restored a revoked grant")
	}
	// A posture retry writes the full posture, compute sharing off.
	if _, err := setNodeSurface(dir, localviewer.SurfaceCompute, true, "cli"); err != nil {
		t.Fatal(err)
	}
	if err := writeSetupPosture(dir, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if p, _ := config.LoadPermissionsStrict(dir); p.ShareCompute {
		t.Fatal("the posture kept compute sharing on")
	}
}

// TestShareComputeCacheFollowsTheFile: the per-job grant read follows every
// change, and a damaged file reads as not granted.
func TestShareComputeCacheFollowsTheFile(t *testing.T) {
	dir := t.TempDir()
	var c setupPostureCache
	if c.shareCompute(dir) {
		t.Fatal("no file reads as granted")
	}
	if err := writeSetupPosture(dir, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if c.shareCompute(dir) || !c.active(dir) {
		t.Fatal("the posture alone must not grant compute sharing")
	}
	if _, err := setNodeSurface(dir, localviewer.SurfaceCompute, true, "cli"); err != nil {
		t.Fatal(err)
	}
	if !c.shareCompute(dir) {
		t.Fatal("the cache missed the grant")
	}
	if _, err := setNodeSurface(dir, localviewer.SurfaceCompute, false, "cli"); err != nil {
		t.Fatal(err)
	}
	if c.shareCompute(dir) {
		t.Fatal("the cache missed the revocation")
	}
	if err := os.WriteFile(filepath.Join(dir, "permissions.yaml"), []byte("setup_posture: cobrowse_only\nshare_compute: true\nfiles: [\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c.shareCompute(dir) || !c.active(dir) {
		t.Fatal("a damaged file must keep the posture and read as not granted")
	}
}
