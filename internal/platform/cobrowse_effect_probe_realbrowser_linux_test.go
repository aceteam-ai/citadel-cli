//go:build linux

package platform

import "testing"

func TestCobrowseRealBrowserEffectProbePostPause(t *testing.T) {
	e := newRealEnv(t)
	runEffectProbeRealBrowser(t, e.manager())
}

func TestCobrowseRealBrowserEffectProbeDetachWhilePaused(t *testing.T) {
	e := newRealEnv(t)
	runEffectProbeDetachRealBrowser(t, e.manager())
}
