//go:build linux

package platform

import "testing"

func TestCobrowseRealBrowserConsole(t *testing.T) {
	e := newRealEnv(t)
	runConsoleRealBrowser(t, e.manager())
}

func TestCobrowseRealBrowserConsoleRefusedPage(t *testing.T) {
	runConsoleRefusedPageRealBrowser(t, newRealEnv(t).manager())
}
