//go:build windows

package platform

import (
	"path/filepath"
	"testing"
)

// TestWindowsRealBrowserOwnerAttach runs the shared owner-attach scenario
// against the real Windows headless runner in local mode (Chrome and Edge CI
// steps); its name matches the existing ^TestWindowsRealBrowser run list
// (citadel-cli#1739 S4).
func TestWindowsRealBrowserOwnerAttach(t *testing.T) {
	requireBrowserIT(t)
	base := filepath.Join(t.TempDir(), "cobrowse-sessions")
	runOwnerAttachRealBrowser(t, newCobrowseSessionManager(base, 2))
}
