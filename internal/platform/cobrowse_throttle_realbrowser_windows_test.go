//go:build windows

package platform

import (
	"path/filepath"
	"testing"
)

func TestWindowsRealBrowserThrottle(t *testing.T) {
	requireBrowserIT(t)
	runThrottleRealBrowser(t, newCobrowseSessionManager(filepath.Join(t.TempDir(), "sessions"), 2))
}
