//go:build linux

package platform

import "testing"

func TestCobrowseRealBrowserEffectGuardHoldAndDecision(t *testing.T) {
	e := newRealEnv(t)
	runEffectGuardRealBrowser(t, e.manager())
}
