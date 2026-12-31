//go:build windows

package platform

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/browserurl"
	"golang.org/x/sys/windows/registry"
)

// externalProtocolWait is how long each trigger is given to reach the
// handler. The positive control shows a real launch lands well inside it.
const externalProtocolWait = 5 * time.Second

// registerTestProtocol registers a per-user URL protocol whose handler only
// creates marker. The key is removed when the test ends.
func registerTestProtocol(t *testing.T, marker string) string {
	t.Helper()
	var token [6]byte
	if _, err := rand.Read(token[:]); err != nil {
		t.Fatal(err)
	}
	scheme := "citadel-ext-" + hex.EncodeToString(token[:])
	base := `Software\Classes\` + scheme
	cmdExe := filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
	keys := []struct {
		path   string
		values map[string]string
	}{
		{base, map[string]string{"": "URL:Citadel external protocol test", "URL Protocol": ""}},
		{base + `\shell`, nil},
		{base + `\shell\open`, nil},
		{base + `\shell\open\command`, map[string]string{"": fmt.Sprintf(`"%s" /d /c type nul > "%s"`, cmdExe, marker)}},
	}
	t.Cleanup(func() {
		for i := len(keys) - 1; i >= 0; i-- {
			if err := registry.DeleteKey(registry.CURRENT_USER, keys[i].path); err != nil {
				t.Logf("remove test protocol key: %v", err)
			}
		}
	})
	for _, k := range keys {
		key, _, err := registry.CreateKey(registry.CURRENT_USER, k.path, registry.SET_VALUE)
		if err != nil {
			t.Fatalf("register test protocol: %v", err)
		}
		for name, value := range k.values {
			if err := key.SetStringValue(name, value); err != nil {
				_ = key.Close()
				t.Fatalf("register test protocol: %v", err)
			}
		}
		_ = key.Close()
	}
	return scheme
}

func markerAppears(marker string, limit time.Duration) bool {
	return waitEffectProbe(limit, func() bool {
		_, err := os.Stat(marker)
		return err == nil
	})
}

// TestWindowsRealBrowserEffectGuardBlocksExternalProtocol is the native proof
// that enables the effect guard on Windows (externalProtocolLaunchProven in
// cobrowse_runner_windows.go). A test-owned handler is registered, shown to
// run when the shell launches its scheme, and then never run when a page in a
// real effect-guard session opens that scheme by a trusted click, a scripted
// navigation with a user gesture, a popup or an iframe.
func TestWindowsRealBrowserEffectGuardBlocksExternalProtocol(t *testing.T) {
	requireBrowserIT(t)
	marker := filepath.Join(t.TempDir(), "handler-ran")
	scheme := registerTestProtocol(t, marker)

	// Positive control: the handler runs when Windows launches the scheme, so
	// a missing marker below means the browser did not launch it.
	rundll := filepath.Join(os.Getenv("SystemRoot"), "System32", "rundll32.exe")
	if err := exec.Command(rundll, "url.dll,FileProtocolHandler", scheme+":control").Run(); err != nil {
		t.Fatalf("positive control launch: %v", err)
	}
	if !markerAppears(marker, 20*time.Second) {
		t.Fatal("positive control: the shell launch did not run the test handler")
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<!doctype html><a id="ext" href="%s:click">open</a>`, scheme)
	}))
	defer page.Close()

	previousProof := externalProtocolLaunchProven
	externalProtocolLaunchProven = func() bool { return true }
	t.Cleanup(func() { externalProtocolLaunchProven = previousProof })
	previous := startSessionEffectProxy
	startSessionEffectProxy = func(onRefused func(string, string)) (*browserurl.EgressGuard, error) {
		return browserurl.StartEgressGuardWithOptions(browserurl.EgressGuardOptions{
			HoldTraffic: true, OnRefused: onRefused,
			Resolve: func(ctx context.Context, host string) ([]netip.Addr, error) {
				if host != "allowed.test" {
					return nil, fmt.Errorf("unknown host")
				}
				return []netip.Addr{netip.MustParseAddr("203.0.113.10")}, nil
			},
			Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if addr != "203.0.113.10:80" {
					return nil, fmt.Errorf("unexpected destination")
				}
				return (&net.Dialer{}).DialContext(ctx, network, page.Listener.Addr().String())
			},
		})
	}
	t.Cleanup(func() { startSessionEffectProxy = previous })

	m := newCobrowseSessionManager(filepath.Join(t.TempDir(), "sessions"), 2)
	st, err := m.StartSessionWithEffectGuard("http://allowed.test/", nil, map[string]struct{}{"http://allowed.test": {}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Stop(st.ID) }()
	if st.EffectGuard != "held_effects_v1" {
		t.Fatalf("guard status = %q", st.EffectGuard)
	}
	if !waitEffectProbe(10*time.Second, func() bool {
		got, err := m.ExtractBounded(st.ID, "#ext", nil, 100)
		return err == nil && got.Text == "open"
	}) {
		t.Fatal("the protocol link page did not load through the armed guard")
	}

	// A trusted input click on the link, the strongest page-side trigger.
	if _, err := m.Click(st.ID, "#ext", nil, nil); err != nil {
		t.Logf("click on the protocol link: %v", err)
	}
	if markerAppears(marker, externalProtocolWait) {
		t.Fatal("a click on a page link launched the external protocol handler")
	}

	s, err := m.sessionForAction(st.ID)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.pinAction()
	if err != nil {
		t.Fatal(err)
	}
	scripts := []string{
		fmt.Sprintf(`location.href = %q`, scheme+":script"),
		fmt.Sprintf(`window.open(%q)`, scheme+":popup"),
		fmt.Sprintf(`(() => { const f = document.createElement('iframe'); f.src = %q; document.body.appendChild(f); })()`, scheme+":frame"),
	}
	for _, expr := range scripts {
		// userGesture gives the script the user activation Chromium requires
		// before it offers an external launch.
		if _, err := p.cdp("Runtime.evaluate", map[string]any{"expression": expr, "userGesture": true}); err != nil {
			t.Logf("evaluate %q: %v", expr, err)
		}
		if markerAppears(marker, externalProtocolWait) {
			t.Fatalf("page script %q launched the external protocol handler", expr)
		}
	}
}
