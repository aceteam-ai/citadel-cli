//go:build windows

package platform

import (
	"path/filepath"
	"testing"
)

// TestWindowsRealBrowserSiteFence runs the shared expected_site scenario
// against the real Windows headless runner. The name matches the CI run list.
func TestWindowsRealBrowserSiteFence(t *testing.T) {
	requireBrowserIT(t)
	runSiteFenceRealBrowser(t, newCobrowseSessionManager(filepath.Join(t.TempDir(), "cobrowse-sessions"), 2))
}
