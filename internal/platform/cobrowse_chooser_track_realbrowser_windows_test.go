//go:build windows

package platform

import (
	"path/filepath"
	"testing"
)

// TestWindowsRealBrowserTrackedChooser runs the shared tracked-chooser
// scenario against the real Windows headless runner (Chrome and Edge CI
// steps); its name matches the existing ^TestWindowsRealBrowser run list
// (citadel-cli#1738 S3).
func TestWindowsRealBrowserTrackedChooser(t *testing.T) {
	requireBrowserIT(t)
	base := filepath.Join(t.TempDir(), "cobrowse-sessions")
	runTrackedChooserWatcherRealBrowser(t, newCobrowseSessionManager(base, 2))
}
