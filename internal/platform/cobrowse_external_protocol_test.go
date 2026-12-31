package platform

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type ignoringProtocolRunner struct {
	xvfbRunner
	stopped *bool
}

func (r ignoringProtocolRunner) Launch(string, string, LaunchOptions) (*cobrowseProc, error) {
	return &cobrowseProc{stop: func() error { *r.stopped = true; return nil }}, nil
}

// A runner that does not report the block (every runner but Linux's) fails an
// effect-guard launch and its browser is stopped.
func TestDefaultLaunchRefusesRunnerWithoutExternalProtocolBlock(t *testing.T) {
	prev := activeBrowserRunner
	t.Cleanup(func() { activeBrowserRunner = prev })
	stopped := false
	activeBrowserRunner = ignoringProtocolRunner{stopped: &stopped}
	_, err := defaultLaunchCobrowseProc(t.TempDir(), "about:blank", LaunchOptions{NoExternalProtocols: true})
	if !errors.Is(err, errExternalProtocolsNotBlocked) || !stopped {
		t.Fatalf("launch = %v, stopped = %v", err, stopped)
	}
}

func writeFakeELF(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("\x7fELF fake"), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

// Only a browser executable is started directly; a sandbox launcher such as
// snap runs its own xdg-open and is refused.
func TestExternalProtocolBrowserAcceptsOnlyBrowserExecutables(t *testing.T) {
	dir := t.TempDir()
	chrome := writeFakeELF(t, dir, "chrome")
	if got, err := externalProtocolBrowser(chrome); err != nil || got != chrome {
		t.Fatalf("chrome = %q, %v", got, err)
	}
	snap := writeFakeELF(t, dir, "snap")
	link := filepath.Join(dir, "chromium")
	if err := os.Symlink(snap, link); err != nil {
		t.Fatal(err)
	}
	if _, err := externalProtocolBrowser(link); !errors.Is(err, errExternalProtocolsNotBlocked) {
		t.Fatalf("snap launcher = %v", err)
	}
}
