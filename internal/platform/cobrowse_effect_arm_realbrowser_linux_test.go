//go:build linux

package platform

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/browserurl"
)

func TestCobrowseRealBrowserMidSessionEffectArmPreservesPage(t *testing.T) {
	var posts, bigs atomic.Int64
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Every host dials this fixture, and Chrome's own background services
		// POST too. Count only the page's request.
		if r.Method == http.MethodPost && r.Host == "allowed.test" && r.URL.Path == "/save" {
			posts.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path == "/big" {
			bigs.Add(1)
			for chunk := make([]byte, 1<<20); r.Context().Err() == nil; {
				if _, err := w.Write(chunk); err != nil {
					return
				}
			}
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<input id="name"><button id="save" onclick="fetch('/save',{method:'POST',body:'value'})">Save</button>`)
	}))
	defer page.Close()
	previous := startSessionEgressGuard
	startSessionEgressGuard = func(onRefused func(string, string)) (*browserurl.EgressGuard, error) {
		return browserurl.StartEgressGuardWithOptions(browserurl.EgressGuardOptions{
			OnRefused: onRefused,
			Resolve: func(context.Context, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("203.0.113.10")}, nil
			},
			Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, page.Listener.Addr().String())
			},
		})
	}
	t.Cleanup(func() { startSessionEgressGuard = previous })
	previousProof := externalProtocolLaunchProven
	externalProtocolLaunchProven = func() bool { return true }
	t.Cleanup(func() { externalProtocolLaunchProven = previousProof })
	m := newRealEnv(t).manager()
	m.SetEgressRequired(func() bool { return true })
	st, err := m.StartSessionWithEffectStandby("http://allowed.test/", nil, false, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Stop(st.ID) }()
	if st.EffectGuard != "standby_v1" {
		t.Fatalf("unarmed status = %q", st.EffectGuard)
	}
	if !waitEffectProbe(10*time.Second, func() bool {
		got, err := m.ExtractBounded(st.ID, "#save", nil, 100)
		return err == nil && got.Text == "Save"
	}) {
		t.Fatal("proxied page did not load")
	}
	s, err := m.sessionForAction(st.ID)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := s.pinAction()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeEvaluate(pin, `localStorage.setItem('login','alive')`); err != nil {
		t.Fatal(err)
	}
	// A response the page never reads must not block the arm (citadel-cli#2733).
	if _, err := runtimeEvaluate(pin, `void fetch('/big').then(r=>{window.big=r})`); err != nil {
		t.Fatal(err)
	}
	if !waitEffectProbe(10*time.Second, func() bool {
		v, err := runtimeEvaluate(pin, `!!window.big`)
		return err == nil && v == true
	}) {
		t.Fatal("the large response did not start")
	}
	time.Sleep(time.Second) // Let every buffer on the way fill.
	s.mu.Lock()
	before := s.proc.browserPID
	s.mu.Unlock()
	armed, err := m.ArmEffectGuard(st.ID, "approved-grant", map[string]struct{}{"http://allowed.test": {}})
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	after := s.proc.browserPID
	s.mu.Unlock()
	if before != after || armed.EffectGuard != "held_effects_v1" || armed.EffectApprovalID != "approved-grant" {
		t.Fatalf("arm restarted browser or did not enable guard: pid %d to %d, status %q", before, after, armed.EffectGuard)
	}
	pin, err = s.pinAction()
	if err != nil {
		t.Fatal(err)
	}
	if value, err := runtimeEvaluate(pin, `localStorage.getItem('login')`); err != nil || value != "alive" {
		t.Fatalf("arm lost page state: %v, %v", value, err)
	}
	if _, err := m.Click(st.ID, "#save", nil, nil); err != nil {
		t.Fatal(err)
	}
	if !waitEffectProbe(10*time.Second, func() bool {
		got, ok := m.SessionStatus(st.ID)
		return ok && len(got.HeldEffects) == 1
	}) || posts.Load() != 0 {
		t.Fatalf("post was not held after mid-session arm: %d", posts.Load())
	}
	held, _ := m.SessionStatus(st.ID)
	if err := m.ServerDecideEffect(st.ID, held.HeldEffects[0].EffectID, false); err != nil {
		t.Fatal(err)
	}
	if !waitEffectProbe(5*time.Second, func() bool {
		got, ok := m.SessionStatus(st.ID)
		return ok && len(got.HeldEffects) == 0
	}) || posts.Load() != 0 {
		t.Fatalf("denied post left the node: %d", posts.Load())
	}
	// An allowed request leaves exactly once.
	if _, err := m.Click(st.ID, "#save", nil, nil); err != nil {
		t.Fatal(err)
	}
	if !waitEffectProbe(10*time.Second, func() bool {
		got, ok := m.SessionStatus(st.ID)
		return ok && len(got.HeldEffects) == 1
	}) {
		t.Fatal("the second post was not held")
	}
	held, _ = m.SessionStatus(st.ID)
	if err := m.ServerDecideEffect(st.ID, held.HeldEffects[0].EffectID, true); err != nil {
		t.Fatal(err)
	}
	if !waitEffectProbe(10*time.Second, func() bool { return posts.Load() > 0 }) {
		t.Fatal("the allowed post did not arrive")
	}
	time.Sleep(time.Second)
	if posts.Load() != 1 || bigs.Load() != 1 {
		t.Fatalf("allowed post sent %d times, held download %d times", posts.Load(), bigs.Load())
	}
}
