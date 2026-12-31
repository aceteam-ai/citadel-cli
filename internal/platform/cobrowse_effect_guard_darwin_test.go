//go:build darwin

package platform

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/browserurl"
)

// lsregisterPath is Launch Services' registration tool. It is not on PATH.
const lsregisterPath = "/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister"

// darwinProtocolProbeSettle is how long the fixture waits for a handler launch
// that must not happen. The positive control shows a real launch arrives well
// inside it.
const darwinProtocolProbeSettle = 8 * time.Second

// requireDarwinBrowserFixture runs the real-browser fixture when it is asked
// for, and always on CI, where a missing browser or tool fails rather than
// skips: macOS effect-guard activation rests on this test passing there.
func requireDarwinBrowserFixture(t *testing.T) {
	t.Helper()
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CI") == "" {
		t.Skip("set CITADEL_COBROWSE_BROWSER_IT=1 to run the macOS real-browser fixture")
	}
}

// darwinProtocolHandler is a test-owned application registered with Launch
// Services as the only handler for a random URL scheme. Any launch of it
// appends a line to marker.
type darwinProtocolHandler struct {
	scheme   string
	bundleID string
	app      string
	marker   string
}

func (h darwinProtocolHandler) launched() bool {
	b, err := os.ReadFile(h.marker)
	return err == nil && len(b) > 0
}

func installDarwinProtocolHandler(t *testing.T) darwinProtocolHandler {
	t.Helper()
	if _, err := os.Stat(lsregisterPath); err != nil {
		t.Fatalf("lsregister is unavailable: %v", err)
	}
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}
	suffix := hex.EncodeToString(raw[:])
	dir := t.TempDir()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	applications := filepath.Join(home, "Applications")
	if err := os.Mkdir(applications, 0o700); err == nil {
		t.Cleanup(func() { _ = os.Remove(applications) })
	} else if !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
	if info, err := os.Lstat(applications); err != nil || !info.IsDir() {
		t.Fatalf("Applications directory is unavailable or not a directory: %v", err)
	}
	app, err := os.MkdirTemp(applications, "CitadelProtocolProbe-*.app")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(app) })
	h := darwinProtocolHandler{
		scheme:   "citadelprobe" + suffix,
		bundleID: "com.example.citadelprobe.probe" + suffix,
		app:      app,
		marker:   filepath.Join(dir, "launched"),
	}
	macOS := filepath.Join(h.app, "Contents", "MacOS")
	if err := os.MkdirAll(macOS, 0o755); err != nil {
		t.Fatal(err)
	}
	plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleIdentifier</key><string>%s</string>
	<key>CFBundleName</key><string>CitadelProtocolProbe</string>
	<key>CFBundleExecutable</key><string>probe</string>
	<key>CFBundlePackageType</key><string>APPL</string>
	<key>CFBundleVersion</key><string>1</string>
	<key>CFBundleURLTypes</key>
	<array>
		<dict>
			<key>CFBundleURLName</key><string>%s</string>
			<key>CFBundleTypeRole</key><string>Editor</string>
			<key>CFBundleURLSchemes</key><array><string>%s</string></array>
		</dict>
	</array>
</dict>
</plist>
`, h.bundleID, h.bundleID, h.scheme)
	if err := os.WriteFile(filepath.Join(h.app, "Contents", "Info.plist"), []byte(plist), 0o644); err != nil {
		t.Fatal(err)
	}
	// Launch Services needs a native app executable. The probe records its
	// launch without reading the URL Apple Event.
	source := fmt.Sprintf(`#include <stdio.h>
int main(void) {
	FILE *marker = fopen(%s, "a");
	if (!marker) return 1;
	fputs("launched\n", marker);
	return fclose(marker) == 0 ? 0 : 1;
}
`, strconv.Quote(h.marker))
	sourcePath := filepath.Join(dir, "probe.c")
	if err := os.WriteFile(sourcePath, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/usr/bin/clang", sourcePath, "-o", filepath.Join(macOS, "probe")).CombinedOutput(); err != nil {
		t.Fatalf("build protocol probe: %v: %s", err, out)
	}
	if out, err := exec.Command(lsregisterPath, "-f", h.app).CombinedOutput(); err != nil {
		t.Fatalf("register protocol probe: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command(lsregisterPath, "-u", h.app).Run() })
	// Registration makes the app a candidate. Select it for this random scheme
	// so open and the browser exercise a real Launch Services handler.
	setDefault := fmt.Sprintf(`ObjC.import("Foundation");
ObjC.import("LaunchServices");
var appURL = $.NSURL.fileURLWithPath(ObjC.wrap(%q));
var status = $.LSRegisterURL(appURL, true);
if (status !== 0) throw new Error("register app URL: " + status);
status = $.LSSetDefaultHandlerForURLScheme(ObjC.wrap(%q), ObjC.wrap(%q));
if (status !== 0) throw new Error("set default handler: " + status);`, h.app, h.scheme, h.bundleID)
	if out, err := exec.Command("/usr/bin/osascript", "-l", "JavaScript", "-e", setDefault).CombinedOutput(); err != nil {
		t.Fatalf("select protocol probe handler: %v: %s", err, out)
	}
	if out, err := exec.Command(lsregisterPath, "-dump").CombinedOutput(); err != nil {
		t.Fatalf("inspect protocol probe registration: %v: %s", err, out)
	} else if !strings.Contains(string(out), h.scheme) {
		t.Fatalf("Launch Services did not list the registered protocol probe scheme %s", h.scheme)
	}
	return h
}

// proveHandlerLaunches is the positive control: the same scheme opened through
// Launch Services must run the handler, or a later "not launched" proves
// nothing.
func proveHandlerLaunches(t *testing.T, h darwinProtocolHandler) {
	t.Helper()
	target := h.scheme + "://positive-control"
	var lastErr error
	var lastOut []byte
	opened := waitEffectProbe(15*time.Second, func() bool {
		lastOut, lastErr = exec.Command("/usr/bin/open", target).CombinedOutput()
		if lastErr != nil {
			time.Sleep(500 * time.Millisecond)
		}
		return lastErr == nil
	})
	if !opened {
		appOut, appErr := exec.Command("/usr/bin/open", "-a", h.app).CombinedOutput()
		t.Fatalf("positive control: open %s: %v: %s; direct app launch: %v: %s", h.scheme, lastErr, lastOut, appErr, appOut)
	}
	if !waitEffectProbe(20*time.Second, h.launched) {
		t.Fatal("positive control: Launch Services did not run the test handler, so the blocked-launch check would prove nothing")
	}
	if err := os.Remove(h.marker); err != nil {
		t.Fatal(err)
	}
}

// TestDarwinEffectGuardBlocksExternalProtocolLaunch is the native proof that
// gates effect-guard activation on macOS (citadel-cli#2544): an effect-guard
// browser whose page asks for a registered external protocol, through a real
// click on a link and through page script, must not make Launch Services run
// the handler.
func TestDarwinEffectGuardBlocksExternalProtocolLaunch(t *testing.T) {
	requireDarwinBrowserFixture(t)
	if _, err := newDefaultBrowserRunner().Discover(); err != nil {
		t.Fatalf("no browser for the macOS effect-guard fixture: %v", err)
	}
	h := installDarwinProtocolHandler(t)
	proveHandlerLaunches(t, h)

	previousProof := externalProtocolLaunchProven
	externalProtocolLaunchProven = func() bool { return true }
	t.Cleanup(func() { externalProtocolLaunchProven = previousProof })

	link := h.scheme + "://link"
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<!doctype html><title>probe</title><a id="link" href=%s style="display:block;width:300px;height:80px">open handler</a>`, jsStringLiteral(link))
	}))
	defer page.Close()
	previousProxy := startSessionEffectProxy
	startSessionEffectProxy = func(onRefused func(string, string)) (*browserurl.EgressGuard, error) {
		return browserurl.StartEgressGuardWithOptions(browserurl.EgressGuardOptions{
			HoldTraffic: true, OnRefused: onRefused,
			Resolve: func(ctx context.Context, host string) ([]netip.Addr, error) {
				if host != "allowed.test" {
					return nil, errors.New("unknown host")
				}
				return []netip.Addr{netip.MustParseAddr("203.0.113.10")}, nil
			},
			Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if addr != "203.0.113.10:80" {
					return nil, errors.New("unexpected destination")
				}
				return (&net.Dialer{}).DialContext(ctx, network, page.Listener.Addr().String())
			},
		})
	}
	t.Cleanup(func() { startSessionEffectProxy = previousProxy })

	m := newCobrowseSessionManager(filepath.Join(t.TempDir(), "sessions"), 2)
	st, err := m.StartSessionWithEffectGuard("http://allowed.test/", nil, map[string]struct{}{"http://allowed.test": {}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Stop(st.ID) }()
	if st.EffectGuard != "held_effects_v1" {
		t.Fatalf("guard status = %q", st.EffectGuard)
	}
	s, err := m.sessionForAction(st.ID)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.pinAction()
	if err != nil {
		t.Fatal(err)
	}
	if !waitEffectProbe(15*time.Second, func() bool {
		got, err := runtimeEvaluate(p, `document.getElementById("link") ? document.getElementById("link").href : ""`)
		return err == nil && got == link
	}) {
		t.Fatal("fixture page did not load in the effect-guard browser")
	}

	// A real mouse click is a user gesture, which is what a browser requires
	// before it will consider an external protocol at all.
	x, y, err := resolveSelectorCenter(p, "#link")
	if err != nil {
		t.Fatal(err)
	}
	for _, typ := range []string{"mousePressed", "mouseReleased"} {
		if _, err := p.Call("Input.dispatchMouseEvent", map[string]any{
			"type": typ, "x": x, "y": y, "button": "left", "clickCount": 1,
		}); err != nil {
			t.Fatalf("click link: %v", err)
		}
	}
	// Page script, with and without the user activation the click left.
	for _, expr := range []string{
		fmt.Sprintf(`(location.href = %s, true)`, jsStringLiteral(h.scheme+"://script-location")),
		fmt.Sprintf(`(window.open(%s), true)`, jsStringLiteral(h.scheme+"://script-open")),
		fmt.Sprintf(`(function(){var f=document.createElement("iframe");f.src=%s;document.body.appendChild(f);return true})()`, jsStringLiteral(h.scheme+"://script-frame")),
	} {
		if _, err := runtimeEvaluate(p, expr); err != nil {
			t.Logf("page script %q: %v", expr, err)
		}
	}
	time.Sleep(darwinProtocolProbeSettle)
	if h.launched() {
		t.Fatal("Launch Services ran the external protocol handler from an effect-guard browser")
	}
	// The browser must still be the one the triggers ran in: a crash would
	// also leave no launch behind.
	if got, err := runtimeEvaluate(p, `1 + 1`); err != nil || got != float64(2) {
		t.Fatalf("effect-guard browser did not survive the triggers: %v, %v", got, err)
	}
}

// TestDarwinExternalProtocolProofEnabled pins that macOS reports the proof
// the fixture above backs, so effect-guard sessions can start there.
func TestDarwinExternalProtocolProofEnabled(t *testing.T) {
	if !externalProtocolLaunchProven() {
		t.Fatal("macOS must report the external-protocol proof its fixture backs")
	}
}
