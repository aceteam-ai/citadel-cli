package cmd

import (
	"errors"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// A real browser manager with no local state dir would run with no egress
// guard, because the guard starts with the owner. It is refused instead.
func TestLocalCobrowseRealBrowserRefusedWithoutOwnerDir(t *testing.T) {
	manager := platform.NewCobrowseSessionManager(t.TempDir(), 1)
	rt := newLocalCobrowseRuntime(localCobrowseOptions{browser: manager, policy: allowAllURLs})
	defer rt.close()
	if err := rt.svc.ClaimOwner(); !errors.Is(err, errLocalCobrowseNoOwner) {
		t.Fatalf("ClaimOwner without an owner dir: %v, want errLocalCobrowseNoOwner", err)
	}
	if got := len(manager.List()); got != 0 {
		t.Fatalf("a session started: %d", got)
	}
}

// A fake browser (no real launch) keeps working without an owner dir.
func TestLocalCobrowseFakeBrowserNeedsNoOwnerDir(t *testing.T) {
	rt := newLocalCobrowseRuntime(localCobrowseOptions{browser: newCmdFakeBrowser(), policy: allowAllURLs})
	defer rt.close()
	if err := rt.svc.ClaimOwner(); err != nil {
		t.Fatalf("fake browser without an owner dir: %v", err)
	}
}

// Local mode must mark its own manager: the pipe decision keys on that mark.
func TestLocalCobrowseMarksItsManagerLocal(t *testing.T) {
	manager := platform.NewCobrowseSessionManager(t.TempDir(), 1)
	rt := newLocalCobrowseRuntime(localCobrowseOptions{browser: manager, policy: allowAllURLs})
	defer rt.close()
	if !manager.LocalMode() {
		t.Fatal("local mode's manager is not marked local")
	}
}
