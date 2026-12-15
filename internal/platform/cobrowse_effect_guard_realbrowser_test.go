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

func runEffectGuardRealBrowser(t *testing.T, m *CobrowseSessionManager) {
	t.Helper()
	var posts atomic.Int64
	var offsite atomic.Int64
	var workerPosts atomic.Int64
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/post" {
			posts.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Host == "else.test" {
			offsite.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path == "/worker-post" {
			workerPosts.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path == "/worker.js" {
			w.Header().Set("Content-Type", "text/javascript")
			fmt.Fprint(w, `self.onmessage=()=>fetch('/worker-post',{method:'POST',body:'value'})`)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!doctype html><input id="name"><button id="post" onclick="fetch('/post',{method:'POST',body:'value'})">send</button><a id="offsite" href="http://else.test/">outside</a><button id="worker" onclick="const w=new Worker('/worker.js');w.postMessage('run')">worker</button>`)
	}))
	defer page.Close()
	previous := startSessionEffectProxy
	startSessionEffectProxy = func(onRefused func(string, string)) (*browserurl.EgressGuard, error) {
		return browserurl.StartEgressGuardWithOptions(browserurl.EgressGuardOptions{
			HoldTraffic: true, OnRefused: onRefused,
			Resolve: func(ctx context.Context, host string) ([]netip.Addr, error) {
				if host != "allowed.test" && host != "else.test" {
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
	st, err := m.StartSessionWithEffectGuard("http://allowed.test/", nil, map[string]struct{}{"http://allowed.test": {}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Stop(st.ID) }()
	if st.EffectGuard != "held_effects_v1" {
		t.Fatalf("guard status = %q", st.EffectGuard)
	}
	if !waitEffectProbe(10*time.Second, func() bool {
		got, err := m.ExtractBounded(st.ID, "#post", nil, 100)
		return err == nil && got.Text == "send"
	}) {
		t.Fatal("same-site GET did not pass the armed guard")
	}
	// A handoff requested by the agent does not grant network pass-through when
	// no viewer is attached. These page effects arrive after the handoff.
	s, err := m.sessionForAction(st.ID)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.pinAction()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Handoff(st.ID); err != nil {
		t.Fatal(err)
	}
	if m.ViewerHasControl(st.ID) {
		t.Fatal("handoff without an attached viewer granted control")
	}
	if _, err := runtimeEvaluate(p, `(fetch('/post',{method:'POST',body:'after-handoff'}), true)`); err != nil {
		t.Fatal(err)
	}
	var handoffEffect string
	if !waitEffectProbe(10*time.Second, func() bool {
		status, ok := m.SessionStatus(st.ID)
		if !ok || len(status.HeldEffects) != 1 {
			return false
		}
		if status.HeldEffects[0].Summary.Origin != "http://allowed.test" {
			return false
		}
		handoffEffect = status.HeldEffects[0].EffectID
		return true
	}) {
		t.Fatal("POST after a viewerless handoff was not held")
	}
	if posts.Load() != 0 {
		t.Fatalf("POST escaped a viewerless handoff: %d", posts.Load())
	}
	if _, err := m.Resume(st.ID); err != nil {
		t.Fatal(err)
	}
	if err := m.DecideEffect(st.ID, handoffEffect, false); err != nil {
		t.Fatal(err)
	}
	if !waitEffectProbe(10*time.Second, func() bool {
		got, err := m.ExtractBounded(st.ID, "#post", nil, 100)
		return err == nil && got.Text == "send"
	}) {
		t.Fatal("page did not remain available after denied handoff effects")
	}
	if _, err := m.Click(st.ID, "#name", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Type(st.ID, "hello"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Click(st.ID, "#post", nil, nil); err != nil {
		t.Fatal(err)
	}
	var heldID string
	if !waitEffectProbe(10*time.Second, func() bool {
		status, ok := m.SessionStatus(st.ID)
		if !ok || len(status.HeldEffects) != 1 {
			return false
		}
		if status.HeldEffects[0].Summary.Origin != "http://allowed.test" {
			t.Fatalf("unredacted held request: %+v", status.HeldEffects[0])
		}
		heldID = status.HeldEffects[0].EffectID
		return true
	}) {
		t.Fatal("POST did not enter the held table")
	}
	if posts.Load() != 0 {
		t.Fatalf("POST escaped before approval: %d", posts.Load())
	}
	if err := m.DecideEffect(st.ID, heldID, true); err != nil {
		t.Fatal(err)
	}
	if !waitEffectProbe(10*time.Second, func() bool { return posts.Load() == 1 }) {
		t.Fatal("approved POST did not send")
	}
	if err := m.DecideEffect(st.ID, heldID, true); err == nil {
		t.Fatal("effect approval replayed")
	}
	if _, err := m.Click(st.ID, "#post", nil, nil); err != nil {
		t.Fatal(err)
	}
	if !waitEffectProbe(10*time.Second, func() bool {
		status, ok := m.SessionStatus(st.ID)
		if !ok || len(status.HeldEffects) != 1 {
			return false
		}
		heldID = status.HeldEffects[0].EffectID
		return true
	}) {
		t.Fatal("second POST did not pause")
	}
	if err := m.DecideEffect(st.ID, heldID, false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if posts.Load() != 1 {
		t.Fatalf("denied POST reached server: %d", posts.Load())
	}
	if _, err := m.Click(st.ID, "#worker", nil, nil); err != nil {
		t.Fatal(err)
	}
	if !waitEffectProbe(10*time.Second, func() bool {
		status, ok := m.SessionStatus(st.ID)
		return ok && status.EffectGuardGap
	}) {
		t.Fatal("worker target was not marked as an interception gap")
	}
	if workerPosts.Load() != 0 {
		t.Fatalf("worker POST escaped: %d", workerPosts.Load())
	}
	if _, err := m.Click(st.ID, "#offsite", nil, nil); err != nil {
		t.Fatal(err)
	}
	if !waitEffectProbe(10*time.Second, func() bool {
		status, ok := m.SessionStatus(st.ID)
		if !ok || len(status.HeldEffects) != 1 {
			return false
		}
		heldID = status.HeldEffects[0].EffectID
		return status.HeldEffects[0].Summary.Origin == "http://else.test"
	}) {
		t.Fatal("off-site top-level GET was not held")
	}
	if offsite.Load() != 0 {
		t.Fatalf("off-site GET escaped before approval: %d", offsite.Load())
	}
	if err := m.DecideEffect(st.ID, heldID, false); err != nil {
		t.Fatal(err)
	}
	// Use another session for a viewerless handoff navigation. A denied
	// top-level navigation can leave its page unavailable to later actions.
	if err := m.Stop(st.ID); err != nil {
		t.Fatal(err)
	}
	other, err := m.StartSessionWithEffectGuard("http://allowed.test/", nil, map[string]struct{}{"http://allowed.test": {}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Stop(other.ID) }()
	if !waitEffectProbe(10*time.Second, func() bool {
		got, err := m.ExtractBounded(other.ID, "#post", nil, 100)
		return err == nil && got.Text == "send"
	}) {
		t.Fatal("second guarded page did not load")
	}
	otherSession, err := m.sessionForAction(other.ID)
	if err != nil {
		t.Fatal(err)
	}
	otherPin, err := otherSession.pinAction()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Handoff(other.ID); err != nil {
		t.Fatal(err)
	}
	if m.ViewerHasControl(other.ID) {
		t.Fatal("handoff without an attached viewer granted control")
	}
	if _, err := runtimeEvaluate(otherPin, `(setTimeout(() => location.assign('http://else.test/'), 0), true)`); err != nil {
		t.Fatal(err)
	}
	if !waitEffectProbe(10*time.Second, func() bool {
		status, ok := m.SessionStatus(other.ID)
		return ok && len(status.HeldEffects) == 1 && status.HeldEffects[0].Summary.Origin == "http://else.test"
	}) {
		t.Fatal("off-site navigation after a viewerless handoff was not held")
	}
	if offsite.Load() != 0 {
		t.Fatalf("off-site navigation escaped a viewerless handoff: %d", offsite.Load())
	}
}
