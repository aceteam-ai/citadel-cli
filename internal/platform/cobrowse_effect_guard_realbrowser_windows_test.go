//go:build windows

package platform

import (
	"path/filepath"
	"testing"
)

func TestWindowsRealBrowserEffectGuardHoldAndDecision(t *testing.T) {
	requireBrowserIT(t)
	runEffectGuardRealBrowser(t, newCobrowseSessionManager(filepath.Join(t.TempDir(), "sessions"), 2))
}
