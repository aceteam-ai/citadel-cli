package platform

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/effectguard"
)

func TestEffectContentTypeRequiresOneStringHeader(t *testing.T) {
	for _, tc := range []struct {
		headers map[string]json.RawMessage
		want    string
	}{
		{map[string]json.RawMessage{"content-type": json.RawMessage(`"application/x-www-form-urlencoded"`)}, "application/x-www-form-urlencoded"},
		{map[string]json.RawMessage{"Content-Type": json.RawMessage(`42`)}, ""},
		{map[string]json.RawMessage{"Content-Type": json.RawMessage(`"a"`), "content-type": json.RawMessage(`"b"`)}, ""},
	} {
		if got := effectContentType(tc.headers); got != tc.want {
			t.Fatalf("content type = %q, want %q", got, tc.want)
		}
	}
}

func TestViewerHeldEffectsRequiresAttachedHealthyCurrentSession(t *testing.T) {
	table, err := effectguard.NewHeldTable("session")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	held, err := table.Hold(effectguard.PausedRequest{SessionID: "cdp", RequestID: "request"}, effectguard.RequestFacts{
		Method: "POST", URL: "https://example.test/private?token=secret", ResourceType: "XHR",
		ContentType: "application/x-www-form-urlencoded", HasBody: true,
	}, []byte("account=private-value"), 1, now, true)
	if err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	s := &cobrowseSession{id: "session", state: SessionRunning, generation: 1, proc: &cobrowseProc{exited: exited}}
	w := &effectWatcher{table: table, session: s}
	w.armed.Store(true)
	s.effectWatcher = w
	m := &CobrowseSessionManager{sessions: map[string]*cobrowseSession{"session": s}}
	if offers, active := m.ViewerHeldEffects("session"); active || len(offers) != 0 {
		t.Fatalf("detached session exposed preview: %+v", offers)
	}
	s.state = SessionAttached
	offers, active := m.ViewerHeldEffects("session")
	if !active || len(offers) != 1 || offers[0].EffectID != held.EffectID || len(offers[0].FormFieldNames) != 1 {
		t.Fatalf("attached preview = %+v, active=%v", offers, active)
	}
	status, _ := s.statusBase()
	b, _ := json.Marshal(status)
	if strings.Contains(string(b), "account") || strings.Contains(string(b), "private-value") || strings.Contains(string(b), "/private") {
		t.Fatalf("status exposed viewer preview: %s", b)
	}
	s.generation++
	if offers, _ := m.ViewerHeldEffects("session"); len(offers) != 0 {
		t.Fatalf("replaced target exposed old preview: %+v", offers)
	}
	s.generation--
	s.effectGap = true
	if _, active := m.ViewerHeldEffects("session"); active {
		t.Fatal("degraded guard exposed preview")
	}
	s.effectGap = false
	w.closed.Store(true)
	if _, active := m.ViewerHeldEffects("session"); active {
		t.Fatal("closed watcher exposed preview")
	}
	w.closed.Store(false)
	close(exited)
	if _, active := m.ViewerHeldEffects("session"); active {
		t.Fatal("stopped browser exposed preview")
	}
	m.mu.Lock()
	delete(m.sessions, "session")
	m.mu.Unlock()
	if _, active := m.ViewerHeldEffects("session"); active {
		t.Fatal("lost session ownership exposed preview")
	}
}
