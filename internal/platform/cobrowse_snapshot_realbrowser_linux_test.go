//go:build linux

package platform

import "testing"

// TestCobrowseRealBrowserSnapshot runs the shared snapshot scenario against the
// real Linux runner. The name matches the CI job's ^TestCobrowseRealBrowser list.
func TestCobrowseRealBrowserSnapshot(t *testing.T) {
	e := newRealEnv(t)
	runSnapshotRealBrowser(t, e.manager())
}
