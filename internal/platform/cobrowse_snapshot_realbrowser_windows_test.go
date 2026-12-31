//go:build windows

package platform

import (
	"path/filepath"
	"testing"
)

// TestWindowsRealBrowserSnapshot runs the shared snapshot scenario against the
// real Windows headless runner (Chrome and Edge CI steps).
func TestWindowsRealBrowserSnapshot(t *testing.T) {
	requireBrowserIT(t)
	base := filepath.Join(t.TempDir(), "cobrowse-sessions")
	runSnapshotRealBrowser(t, newCobrowseSessionManager(base, 2))
}
