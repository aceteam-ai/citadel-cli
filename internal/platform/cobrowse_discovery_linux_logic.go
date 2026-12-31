// internal/platform/cobrowse_discovery_linux_logic.go
//
// Linux browser discovery (citadel-cli#1806). Co-browse prefers the Google
// Chrome stable the user installed, which its own updater keeps current, and
// falls back to Chromium. The decision is a pure function over injected probes,
// untagged, so the order is pinned by tests on every CI host.
package platform

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// linuxBrowserNames is the PATH search order: user-installed Chrome stable
// first (google-chrome-stable is the package's own command, google-chrome its
// alternatives link), then Chromium under its distribution names.
var linuxBrowserNames = []string{"google-chrome-stable", "google-chrome", "chromium", "chromium-browser", "chrome"}

// linuxBrowserAliases maps the browser names EnvCobrowseBrowser accepts on
// Linux to the PATH names that search is restricted to.
var linuxBrowserAliases = map[string][]string{
	"chrome":   {"google-chrome-stable", "google-chrome", "chrome"},
	"chromium": {"chromium", "chromium-browser"},
}

// linuxBrowserProbe is the injected view of a Linux machine discovery reads.
type linuxBrowserProbe struct {
	// getenv reads an environment variable; nil means no override is honored.
	getenv func(string) string
	// isExec reports whether path is an existing executable regular file.
	isExec func(string) bool
	// lookPath resolves a command on PATH.
	lookPath func(string) (string, error)
}

// discoverLinuxBrowser returns the browser to launch, searching in this order:
//
//  1. EnvCobrowseBrowser: an executable path (a missing file is an error, never
//     a fallback), or a name, "chrome" or "chromium", which runs the PATH search
//     restricted to that kind
//  2. linuxBrowserNames on PATH, in order
//
// On failure the error wraps ErrNoBrowser and lists every name searched.
func discoverLinuxBrowser(p linuxBrowserProbe) (BrowserInfo, error) {
	names := linuxBrowserNames
	only := ""
	if p.getenv != nil {
		if override := strings.Trim(strings.TrimSpace(p.getenv(EnvCobrowseBrowser)), `"`); override != "" {
			if strings.Contains(override, "/") {
				if p.isExec != nil && p.isExec(override) {
					return BrowserInfo{Path: override, Kind: browserKindForPath(override)}, nil
				}
				return BrowserInfo{}, fmt.Errorf("%w: %s=%s is not an existing executable file",
					ErrNoBrowser, EnvCobrowseBrowser, override)
			}
			alias, ok := linuxBrowserAliases[strings.ToLower(override)]
			if !ok {
				return BrowserInfo{}, fmt.Errorf("%w: %s=%s is not an executable path or a known browser name; use a path to the browser executable, or one of: chrome, chromium",
					ErrNoBrowser, EnvCobrowseBrowser, override)
			}
			names, only = alias, strings.ToLower(override)
		}
	}
	var searched []string
	if p.lookPath != nil {
		for _, name := range names {
			searched = append(searched, "PATH:"+name)
			if path, err := p.lookPath(name); err == nil && path != "" {
				// Keep the command name, as the historical lookup did: Kind is
				// classified by name, and google-chrome resolves through an
				// alternatives link whose target is not named for the browser.
				return BrowserInfo{Path: name, Kind: browserKindForPath(name)}, nil
			}
		}
	}
	if only != "" {
		return BrowserInfo{}, fmt.Errorf("%w: %s=%s, no %s found (searched: %s)",
			ErrNoBrowser, EnvCobrowseBrowser, only, only, strings.Join(searched, "; "))
	}
	return BrowserInfo{}, fmt.Errorf("%w: install Google Chrome (google-chrome-stable) or Chromium, or set %s (searched: %s)",
		ErrNoBrowser, EnvCobrowseBrowser, strings.Join(searched, "; "))
}

// systemLinuxBrowserProbe reads the real environment and PATH.
func systemLinuxBrowserProbe() linuxBrowserProbe {
	return linuxBrowserProbe{
		getenv: os.Getenv,
		isExec: func(p string) bool {
			fi, err := os.Stat(p)
			return err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
		},
		lookPath: exec.LookPath,
	}
}
