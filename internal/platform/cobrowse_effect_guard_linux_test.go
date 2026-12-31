//go:build linux

package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/browserurl"
)

// externalProtocolScheme is the test-owned protocol. Nothing on a host
// registers it, so only the fixture's handler can ever receive it.
const externalProtocolScheme = "citadelprototest"

// externalProtocolPage links to the test protocol and mailto, and has a button
// whose script opens the protocol.
const externalProtocolPage = `<!doctype html><title>protocols</title>
<p><a id="link" href="citadelprototest:link">link</a></p>
<p><button id="script" onclick="location.href = 'citadelprototest:script'">script</button></p>
<p><a id="mail" href="mailto:nobody@example.invalid">mail</a></p>`

// seededProtocolProfile is a SessionProfile whose working dir already allows
// the test protocol from the given origins without a prompt, as a user who
// ticked "always allow" would have. Only the launch policy then stands between
// a page and the handler.
type seededProtocolProfile struct{ origins []string }

func (p seededProtocolProfile) Materialize(dir string) error {
	return writeProtocolAllowPrefs(dir, p.origins)
}
func (seededProtocolProfile) Persist(string) error { return nil }
func (seededProtocolProfile) Close() error         { return nil }

func writeProtocolAllowPrefs(profileDir string, origins []string) error {
	pairs := map[string]any{}
	for _, o := range origins {
		pairs[o] = map[string]any{externalProtocolScheme: true, "mailto": true}
	}
	b, err := json.Marshal(map[string]any{
		"protocol_handler": map[string]any{"allowed_origin_protocol_pairs": pairs},
	})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(profileDir, "Default"), 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(profileDir, "Default", "Preferences"), b, 0o600)
}

// installProtocolHandler puts test-owned xdg-open and xdg-email first on this
// process's PATH, which every browser it launches inherits. Each records the
// URL it was given in the returned file.
func installProtocolHandler(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	marker := filepath.Join(dir, "launched")
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range externalLaunchers {
		script := fmt.Sprintf("#!/bin/sh\nprintf '%%s %%s\\n' %s \"$*\" >> %s\n", name, strconv.Quote(marker))
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return marker
}

func handlerLaunches(marker string) string {
	b, _ := os.ReadFile(marker)
	return string(b)
}

// triggerExternalProtocols opens the test protocol from a page link, then from
// a script, then a mailto link. Each is a real mouse click through the
// browser's input pipeline, which is what lets Chrome start another launch
// after the first one on a page.
func triggerExternalProtocols(port int) error {
	for _, id := range []string{"link", "script", "mail"} {
		v, err := cdpCommand(port, "Runtime.evaluate", map[string]any{
			"expression":    fmt.Sprintf(`(() => { const r = document.getElementById(%q).getBoundingClientRect(); return [r.x + r.width/2, r.y + r.height/2]; })()`, id),
			"returnByValue": true,
		})
		if err != nil {
			return fmt.Errorf("locate %s: %w", id, err)
		}
		res, _ := v["result"].(map[string]any)
		xy, _ := res["value"].([]any)
		if len(xy) != 2 {
			return fmt.Errorf("locate %s: %v", id, v)
		}
		for _, typ := range []string{"mousePressed", "mouseReleased"} {
			if _, err := cdpCommand(port, "Input.dispatchMouseEvent", map[string]any{
				"type": typ, "x": xy[0], "y": xy[1], "button": "left", "clickCount": 1,
			}); err != nil {
				return fmt.Errorf("click %s: %w", id, err)
			}
		}
		time.Sleep(2 * time.Second)
	}
	return nil
}

// TestCobrowseRealBrowserExternalProtocolBlocked is the native Linux proof
// behind hostBlocksExternalProtocols (citadel-cli#2179). The control shows the
// same browser, profile allowance and page do start the test-owned handler
// without the policy; the effect-guard session shows they never do with it.
func TestCobrowseRealBrowserExternalProtocolBlocked(t *testing.T) {
	e := newRealEnv(t)
	marker := installProtocolHandler(t)

	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, externalProtocolPage)
	}))
	defer direct.Close()

	t.Run("control: unblocked browser starts the handler", func(t *testing.T) {
		// Under the env's base dir, whose cleanup waits for browser helpers.
		profile := filepath.Join(e.base, "control")
		if err := writeProtocolAllowPrefs(profile, []string{direct.URL}); err != nil {
			t.Fatal(err)
		}
		proc, err := launchXvfbCobrowseProc(profile, direct.URL, LaunchOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = proc.stop() }()
		if !waitUntilReal(20*time.Second, func() bool {
			v, err := cdpCommand(proc.debugPort, "Runtime.evaluate", map[string]any{"expression": `!!document.getElementById("link")`, "returnByValue": true})
			return err == nil && fmt.Sprint(v["result"]) == "map[type:boolean value:true]"
		}) {
			t.Fatal("control page did not load")
		}
		if err := triggerExternalProtocols(proc.debugPort); err != nil {
			t.Fatal(err)
		}
		if !waitUntilReal(15*time.Second, func() bool {
			got := handlerLaunches(marker)
			return strings.Contains(got, "xdg-open citadelprototest:script") && strings.Contains(got, "xdg-open citadelprototest:link")
		}) {
			t.Fatalf("the fixture cannot prove a block: the unblocked browser did not start the handler for a script and a link (got %q)", handlerLaunches(marker))
		}
	})
	if t.Failed() {
		return
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, externalProtocolPage)
	}))
	defer page.Close()
	previous := startSessionEgressGuard
	startSessionEgressGuard = func(onRefused func(string, string)) (*browserurl.EgressGuard, error) {
		return browserurl.StartEgressGuardWithOptions(browserurl.EgressGuardOptions{
			OnRefused: onRefused,
			// A routing-only proxy, so it serves the localhost origin below.
			AllowAllAddresses: true,
			Resolve: func(context.Context, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("203.0.113.10")}, nil
			},
			Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, page.Listener.Addr().String())
			},
		})
	}
	t.Cleanup(func() { startSessionEgressGuard = previous })
	if !externalProtocolLaunchProven() {
		t.Fatal("Linux must report the external-protocol proof this test provides")
	}

	m := e.manager()
	m.SetEgressRequired(func() bool { return true })
	// Chrome honors a saved protocol allowance only for a potentially
	// trustworthy origin. localhost is one, and the stub guard serves it from
	// the fixture like any other name.
	st, err := m.StartSessionWithEffectStandby("http://localhost/", seededProtocolProfile{origins: []string{"http://localhost"}}, false, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Stop(st.ID) }()
	if st.EffectGuard != "standby_v1" {
		t.Fatalf("status = %q, want an effect-guard standby session", st.EffectGuard)
	}
	m.mu.Lock()
	s := m.sessions[st.ID]
	m.mu.Unlock()
	s.mu.Lock()
	blocked, pid := s.noExternalProtocols && s.proc.externalProtocolsBlocked, s.proc.browserPID
	s.mu.Unlock()
	if !blocked {
		t.Fatal("effect-guard session launched without the external-protocol block")
	}
	assertBrowserLaunchersRefuse(t, pid)
	if !waitUntilReal(20*time.Second, func() bool {
		got, err := m.ExtractBounded(st.ID, "#link", nil, 100)
		return err == nil && got.Text == "link"
	}) {
		t.Fatal("guarded page did not load")
	}
	if err := triggerExternalProtocols(st.DebugPort); err != nil {
		t.Fatal(err)
	}
	// A real input click through the session as well.
	if _, err := m.Click(st.ID, "#link", nil, nil); err != nil {
		t.Fatalf("session click: %v", err)
	}
	// The same triggers start the handler within a few seconds when the
	// block is removed; give the blocked browser longer before concluding.
	time.Sleep(8 * time.Second)
	if got, ok := m.SessionStatus(st.ID); !ok || got.State != SessionRunning {
		t.Fatalf("session did not stay up for the whole check: %+v", got.State)
	}
	if got := handlerLaunches(marker); got != "" {
		t.Fatalf("effect-guard browser started an external protocol handler: %q", got)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("handler marker exists: %v", err)
	}
}

// assertBrowserLaunchersRefuse reads the running browser's own environment and
// checks that its PATH finds a refusing program under every launcher name.
func assertBrowserLaunchersRefuse(t *testing.T, pid int) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "environ"))
	if err != nil {
		t.Fatal(err)
	}
	path := ""
	for _, kv := range bytes.Split(raw, []byte{0}) {
		if bytes.HasPrefix(kv, []byte("PATH=")) {
			path = string(kv[len("PATH="):])
		}
	}
	for _, name := range externalLaunchers {
		found := ""
		for _, dir := range filepath.SplitList(path) {
			cand := filepath.Join(dir, name)
			if fi, err := os.Stat(cand); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
				found = cand
				break
			}
		}
		target, err := filepath.EvalSymlinks(found)
		if found == "" || err != nil || filepath.Base(filepath.Dir(found)) != noExternalDirName || filepath.Base(target) != "false" {
			t.Fatalf("browser PATH finds %s at %q (%q, %v), want the refusing launcher", name, found, target, err)
		}
	}
}
