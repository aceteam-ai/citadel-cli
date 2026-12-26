//go:build linux

package platform

import "testing"

// TestCobrowseRealBrowserOwnerAttach runs the shared owner-attach scenario
// against the real Linux runner in local mode (citadel-cli#1739 S4). Opt-in
// like the other real-browser tests; the name matches the CI job's
// ^TestCobrowseRealBrowser list.
func TestCobrowseRealBrowserOwnerAttach(t *testing.T) {
	e := newRealEnv(t)
	runOwnerAttachRealBrowser(t, e.manager())
}
