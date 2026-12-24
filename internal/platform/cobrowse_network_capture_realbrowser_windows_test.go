//go:build windows

package platform

import (
	"path/filepath"
	"testing"
)

func TestWindowsRealBrowserNetworkCapture(t *testing.T) {
	requireBrowserIT(t)
	runNetworkCaptureRealBrowser(t, newCobrowseSessionManager(filepath.Join(t.TempDir(), "sessions"), 2))
}
