package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/browserurl"
)

// startGuardedFixture serves handler as allowed.test and else.test behind a
// guarded session opened on http://allowed.test/, and waits for the page.
func startGuardedFixture(t *testing.T, m *CobrowseSessionManager, handler http.HandlerFunc) CobrowseSessionStatus {
	t.Helper()
	previousProof := externalProtocolLaunchProven
	externalProtocolLaunchProven = func() bool { return true }
	t.Cleanup(func() { externalProtocolLaunchProven = previousProof })
	page := httptest.NewServer(handler)
	t.Cleanup(page.Close)
	previous := startSessionEffectProxy
	startSessionEffectProxy = func(onRefused func(string, string)) (*browserurl.EgressGuard, error) {
		return browserurl.StartEgressGuardWithOptions(browserurl.EgressGuardOptions{
			HoldTraffic: true, OnRefused: onRefused,
			Resolve: func(_ context.Context, host string) ([]netip.Addr, error) {
				if host != "allowed.test" && host != "else.test" {
					return nil, fmt.Errorf("unknown host")
				}
				return []netip.Addr{netip.MustParseAddr("203.0.113.10")}, nil
			},
			Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, page.Listener.Addr().String())
			},
		})
	}
	t.Cleanup(func() { startSessionEffectProxy = previous })
	st, err := m.StartSessionWithEffectGuard("http://allowed.test/", nil, map[string]struct{}{"http://allowed.test": {}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Stop(st.ID) })
	if !waitEffectProbe(20*time.Second, func() bool {
		got, err := m.ExtractBounded(st.ID, "#ready", nil, 100)
		return err == nil && got.Text == "ready"
	}) {
		t.Fatal("guarded page did not load")
	}
	return st
}

// evalInSession runs script in the session's page.
func evalInSession(t *testing.T, m *CobrowseSessionManager, id, script string) {
	t.Helper()
	s, err := m.sessionForAction(id)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.pinAction()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeEvaluate(p, script); err != nil {
		t.Fatal(err)
	}
}

func runNetworkCaptureRealBrowser(t *testing.T, m *CobrowseSessionManager) {
	st := startGuardedFixture(t, m, func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "sid", Value: captureSentinel})
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!doctype html><link rel="icon" href="data:,"><span id="ready">ready</span>`)
	})
	if st.NetworkCapture != NetworkCaptureV1 {
		t.Fatalf("status capability = %q", st.NetworkCapture)
	}
	// A cross-origin read without CORS fails in the browser. The guard refuses
	// a beacon, so that one is blocked.
	evalInSession(t, m, st.ID, `(fetch('/ok?page=2&token=`+captureSentinel+`',{headers:{Authorization:'Bearer `+captureSentinel+`'}}),
		fetch('http://else.test/failed').catch(()=>{}),
		navigator.sendBeacon('/blocked','`+captureSentinel+`'), true)`)

	var got NetworkReadResult
	find := func(part string) *NetworkEntry {
		for i := range got.Entries {
			if strings.Contains(got.Entries[i].URL, part) {
				return &got.Entries[i]
			}
		}
		return nil
	}
	if !waitEffectProbe(20*time.Second, func() bool {
		var err error
		got, err = m.NetworkRead(st.ID, 0, networkCaptureEntries)
		return err == nil && find("/ok") != nil && find("/failed") != nil && find("/blocked") != nil
	}) {
		t.Fatalf("requests missing from the capture: %+v", got)
	}
	if e := got.Entries[0]; e.URL != "http://allowed.test/" || e.Type != "Document" || e.Status != 200 || e.Size == 0 {
		t.Errorf("first entry is not the start page: %+v", e)
	}
	if e := find("/ok"); e.URL != "http://allowed.test/ok?page=2&token=REDACTED" || e.Status != 200 || e.Failure != "" || e.Timing.DurationMS == nil {
		t.Errorf("ok entry = %+v", e)
	}
	if e := find("/failed"); !strings.HasPrefix(e.Failure, "net::") || e.BlockedReason != "" {
		t.Errorf("failed entry = %+v", e)
	}
	if e := find("/blocked"); !strings.HasPrefix(e.Failure, "net::ERR_BLOCKED_BY_CLIENT") || e.BlockedReason == "" || e.Method != "POST" {
		t.Errorf("blocked entry = %+v", e)
	}
	out, _ := json.Marshal(got)
	if strings.Contains(string(out), captureSentinel) {
		t.Fatalf("credential in a read: %s", out)
	}
	// The guard still holds a write, and a held write is not yet an entry.
	evalInSession(t, m, st.ID, `(fetch('/held',{method:'POST',body:'x'}).catch(()=>{}), true)`)
	if !waitEffectProbe(10*time.Second, func() bool {
		now, ok := m.SessionStatus(st.ID)
		return ok && now.EffectGuard == "held_effects_v1" && len(now.HeldEffects) == 1
	}) {
		t.Fatal("the guard no longer holds a POST")
	}
	if got, err := m.NetworkRead(st.ID, got.NextSeq, networkCaptureEntries); err != nil || strings.Contains(fmt.Sprint(got), "/held") {
		t.Fatalf("read after a held POST = %+v, %v", got, err)
	}
}
