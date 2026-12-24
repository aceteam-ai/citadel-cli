// internal/platform/cobrowse_requirements.go
//
// What a co-browse session needs on each OS (citadel-cli#1548). Both status
// surfaces (the node's COBROWSE_SESSION status list and local mode's
// local_cobrowse_status) report it, so a caller can tell what is missing
// without reading the docs. It is static on purpose: no browser discovery and
// no container-engine call, so status stays cheap and never puts local paths
// (which name the user's home dir) into a remote job result.
package platform

import (
	"fmt"
	"runtime"
)

// MinHeadlessBrowserMajor is the first Chromium release with --headless=new,
// which the macOS and Windows runners launch with.
const MinHeadlessBrowserMajor = 109

// CobrowseHost describes this machine's co-browse runner and its requirements.
type CobrowseHost struct {
	// OS is runtime.GOOS.
	OS string `json:"os"`
	// Runner is the host runner's name ("xvfb" or "headless").
	Runner string `json:"runner"`
	// Requirements lists what must be installed for a session to start.
	Requirements []string `json:"requirements"`
}

// CobrowseHostInfo reports this OS's host runner and requirements. It names
// the host runner, never the container runner, so it does no engine call.
func CobrowseHostInfo() CobrowseHost {
	return CobrowseHost{
		OS:           runtime.GOOS,
		Runner:       browserSelector.host.Name(),
		Requirements: cobrowseRequirementsFor(runtime.GOOS),
	}
}

// cobrowseRequirementsFor is the per-OS requirement list. Each entry follows
// that OS's runner: discovery order and display handling live in
// discoverLinuxBrowser and resolveCobrowseDisplay (Linux), discoverMacBrowser
// (macOS) and the Windows discovery in cobrowse_runner_windows.go.
func cobrowseRequirementsFor(goos string) []string {
	switch goos {
	case "windows":
		return []string{
			"Windows 10 or 11 (x64)",
			fmt.Sprintf("Microsoft Edge or Google Chrome %d or newer (installed, not necessarily on PATH)", MinHeadlessBrowserMajor),
			"browser automation (remote debugging) not disabled by organization policy",
		}
	case "darwin":
		return []string{
			fmt.Sprintf("Google Chrome, Microsoft Edge, Chromium or Chrome Canary %d or newer, in /Applications, ~/Applications or on PATH", MinHeadlessBrowserMajor),
			"a home directory (session files live under ~/Library/Caches/Citadel)",
		}
	default:
		return []string{
			"Google Chrome stable (google-chrome-stable or google-chrome, preferred), or chromium, chromium-browser or chrome on PATH",
			"Xvfb on PATH, unless " + EnvCobrowseDisplay + " names an X display",
		}
	}
}
