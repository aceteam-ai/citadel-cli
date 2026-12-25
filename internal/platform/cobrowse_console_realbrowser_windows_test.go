//go:build windows

package platform

import (
	"path/filepath"
	"testing"
)

func TestWindowsRealBrowserConsole(t *testing.T) {
	requireBrowserIT(t)
	runConsoleRealBrowser(t, newCobrowseSessionManager(filepath.Join(t.TempDir(), "cobrowse-sessions"), 2))
}

func TestWindowsRealBrowserConsoleRefusedPage(t *testing.T) {
	requireBrowserIT(t)
	runConsoleRefusedPageRealBrowser(t, newCobrowseSessionManager(filepath.Join(t.TempDir(), "cobrowse-sessions"), 2))
}
