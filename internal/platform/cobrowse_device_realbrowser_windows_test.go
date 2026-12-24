//go:build windows

package platform

import (
	"path/filepath"
	"testing"
)

func TestWindowsRealBrowserDevicePresets(t *testing.T) {
	requireBrowserIT(t)
	runDevicePresetsRealBrowser(t, newCobrowseSessionManager(filepath.Join(t.TempDir(), "cobrowse-sessions"), 2))
}
