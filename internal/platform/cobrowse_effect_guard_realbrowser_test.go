package platform

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/browserurl"
	"github.com/gorilla/websocket"
)

func runEffectGuardRealBrowser(t *testing.T, m *CobrowseSessionManager) {
	previousProof := externalProtocolLaunchProven
	externalProtocolLaunchProven = func() bool { return true }
	t.Cleanup(func() { externalProtocolLaunchProven = previousProof })
	var posts atomic.Int64
	var offsite atomic.Int64
	var workerPosts atomic.Int64
	var sockets atomic.Int64
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws" {
			c, err := (&websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}).Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer c.Close()
			for {
				if _, _, err := c.ReadMessage(); err != nil {
					return
				}
				sockets.Add(1)
			}
		}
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
		fmt.Fprint(w, `<!doctype html><input id="name"><button id="post" onclick="fetch('/post',{method:'POST',body:'value'})">send</button><a id="offsite" href="http://else.test/">outside</a><button id="worker" onclick="const w=new Worker('/worker.js');w.postMessage('run')">worker</button><span id="socket">socket</span>`)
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
	if st.Egress != EgressProxyOnly {
		t.Fatalf("egress status = %q, want %q", st.Egress, EgressProxyOnly)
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
	// Only an attached viewer can decide; with none the effect stays held.
	if err := m.HumanDecideEffect(st.ID, handoffEffect, true); !errors.Is(err, ErrEffectNoViewer) {
		t.Fatalf("decision without a viewer: %v", err)
	}
	if posts.Load() != 0 {
		t.Fatalf("POST escaped a refused decision: %d", posts.Load())
	}
	if !m.MarkAttached(st.ID) {
		t.Fatal("viewer could not attach")
	}
	if err := m.HumanDecideEffect(st.ID, handoffEffect, false); err != nil {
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
	// This ordinary form fixture used three scripted inputs: focus, type,
	// submit. It produced one human effect decision. Three decisions would
	// be needed under a per-action model; the live platform rate is not measured.
	const formActions = 3
	if status, ok := m.SessionStatus(st.ID); !ok || len(status.HeldEffects) != 1 || len(status.HeldEffects) >= formActions {
		t.Fatalf("form flow did not reduce approval count: status=%+v", status)
	}
	t.Logf("ordinary form fixture: %d scripted actions, 1 held effect; a per-action model would require %d decisions", formActions, formActions)
	if posts.Load() != 0 {
		t.Fatalf("POST escaped before approval: %d", posts.Load())
	}
	if err := m.HumanDecideEffect(st.ID, heldID, true); err != nil {
		t.Fatal(err)
	}
	if !waitEffectProbe(10*time.Second, func() bool { return posts.Load() == 1 }) {
		t.Fatal("approved POST did not send")
	}
	if err := m.HumanDecideEffect(st.ID, heldID, true); err == nil {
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
	if err := m.HumanDecideEffect(st.ID, heldID, false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if posts.Load() != 1 {
		t.Fatalf("denied POST reached server: %d", posts.Load())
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
	if err := m.HumanDecideEffect(st.ID, heldID, false); err != nil {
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
	if err := m.Stop(other.ID); err != nil {
		t.Fatal(err)
	}
	runEffectGuardGapSessions(t, m, func() int64 { return workerPosts.Load() }, func() int64 { return sockets.Load() })
}

// runEffectGuardGapSessions checks the two coverage gaps on fresh sessions:
// a dedicated worker leaves the session flagged and every input action
// refused, and a WebSocket (which Fetch never pauses) ends the session.
func runEffectGuardGapSessions(t *testing.T, m *CobrowseSessionManager, workerPosts, sockets func() int64) {
	gap, err := m.StartSessionWithEffectGuard("http://allowed.test/", nil, map[string]struct{}{"http://allowed.test": {}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Stop(gap.ID) }()
	if !waitEffectProbe(10*time.Second, func() bool {
		got, err := m.ExtractBounded(gap.ID, "#worker", nil, 100)
		return err == nil && got.Text == "worker"
	}) {
		t.Fatal("gap session page did not load")
	}
	if _, err := m.Click(gap.ID, "#worker", nil, nil); err != nil {
		t.Fatal(err)
	}
	if !waitEffectProbe(10*time.Second, func() bool {
		status, ok := m.SessionStatus(gap.ID)
		return ok && status.EffectGuardGap
	}) {
		t.Fatal("worker target was not marked as an interception gap")
	}
	if workerPosts() != 0 {
		t.Fatalf("worker POST escaped: %d", workerPosts())
	}
	if _, err := m.Type(gap.ID, "x"); !errors.Is(err, ErrEffectGuardGap) {
		t.Fatalf("type after a gap: %v", err)
	}
	if _, err := m.Key(gap.ID, "Enter"); !errors.Is(err, ErrEffectGuardGap) {
		t.Fatalf("key after a gap: %v", err)
	}
	if _, err := m.Navigate(gap.ID, "http://allowed.test/"); !errors.Is(err, ErrEffectGuardGap) {
		t.Fatalf("navigate after a gap: %v", err)
	}
	if _, err := m.Click(gap.ID, "#post", nil, nil); !errors.Is(err, ErrEffectGuardGap) {
		t.Fatalf("click after a gap: %v", err)
	}
	if err := m.Stop(gap.ID); err != nil {
		t.Fatal(err)
	}

	ws, err := m.StartSessionWithEffectGuard("http://allowed.test/", nil, map[string]struct{}{"http://allowed.test": {}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Stop(ws.ID) }()
	if !waitEffectProbe(10*time.Second, func() bool {
		got, err := m.ExtractBounded(ws.ID, "#socket", nil, 100)
		return err == nil && got.Text == "socket"
	}) {
		t.Fatal("socket session page did not load")
	}
	s, err := m.sessionForAction(ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.pinAction()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeEvaluate(p, `(window.sock = new WebSocket('ws://allowed.test/ws'), window.sock.onopen = () => window.sock.send('value'), true)`); err != nil {
		t.Fatal(err)
	}
	if !waitEffectProbe(10*time.Second, func() bool {
		status, ok := m.SessionStatus(ws.ID)
		return !ok || status.EffectGuard != "held_effects_v1" || status.EffectGuardGap
	}) {
		t.Fatal("a WebSocket left the session reporting an armed guard")
	}
	if _, err := m.Click(ws.ID, "#post", nil, nil); err == nil {
		t.Fatal("action ran after a WebSocket in a guarded session")
	}
	time.Sleep(500 * time.Millisecond)
	if sockets() != 0 {
		t.Fatalf("WebSocket data reached the server: %d", sockets())
	}
}
