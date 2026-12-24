//go:build windows

package platform

import (
	"path/filepath"
	"testing"
)

func TestWindowsRealBrowserEffectProbePostPause(t *testing.T) {
	requireBrowserIT(t)
	runEffectProbeRealBrowser(t, newCobrowseSessionManager(filepath.Join(t.TempDir(), "sessions"), 2))
}

func TestWindowsRealBrowserEffectProbeDetachWhilePaused(t *testing.T) {
	requireBrowserIT(t)
	runEffectProbeDetachRealBrowser(t, newCobrowseSessionManager(filepath.Join(t.TempDir(), "sessions"), 2))
}
