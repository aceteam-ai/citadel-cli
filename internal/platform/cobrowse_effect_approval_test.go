package platform

import (
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/effectguard"
)

// HeldEffectApprovals answers only for a live watcher on a session with an
// attached viewer, the same gate HumanDecideEffect applies.
func TestHeldEffectApprovalsRequireAttachedViewer(t *testing.T) {
	m := newCobrowseSessionManager(t.TempDir(), 1)
	table, err := effectguard.NewHeldTable("cb-a")
	if err != nil {
		t.Fatal(err)
	}
	facts := effectguard.RequestFacts{Method: "POST", URL: "https://example.com/apply?x=1", ResourceType: "Document", HasBody: true, TopLevel: true, TopLevelKnown: true, ContentType: "application/x-www-form-urlencoded"}
	if _, err := table.Hold(effectguard.PausedRequest{SessionID: "s", RequestID: "r"}, facts, []byte("name=Ada"), 1, time.Now(), true); err != nil {
		t.Fatal(err)
	}
	w := &effectWatcher{table: table}
	w.armed.Store(true)
	s := &cobrowseSession{id: "cb-a", state: SessionRunning, generation: 1, proc: &cobrowseProc{}, effectWatcher: w}
	m.mu.Lock()
	m.sessions[s.id] = s
	m.mu.Unlock()

	if _, ok := m.HeldEffectApprovals("missing"); ok {
		t.Fatal("unknown session answered")
	}
	if _, ok := m.HeldEffectApprovals(s.id); ok {
		t.Fatal("answered with no attached viewer")
	}
	s.mu.Lock()
	s.state = SessionAttached
	s.mu.Unlock()
	got, ok := m.HeldEffectApprovals(s.id)
	if !ok || len(got) != 1 || got[0].Path != "/apply" || len(got[0].Fields) != 1 || got[0].Fields[0].Value != "Ada" {
		t.Fatalf("approvals = %+v, %v", got, ok)
	}
	// A status read still carries the origin-only summary.
	if list := table.List(time.Now()); len(list) != 1 || list[0].Summary.Origin != "https://example.com" {
		t.Fatalf("status summary = %+v", list)
	}
	for name, set := range map[string]func(bool){
		"handoff":    func(on bool) { s.explicitHandoff = on },
		"gap":        func(on bool) { s.effectGap = on },
		"unarmed":    func(on bool) { w.armed.Store(!on) },
		"generation": func(on bool) { s.generation = map[bool]uint64{true: 2, false: 1}[on] },
	} {
		set(true)
		if got, _ := m.HeldEffectApprovals(s.id); len(got) != 0 {
			t.Fatalf("%s: approval shown: %+v", name, got)
		}
		set(false)
	}
	w.closed.Store(true)
	if _, ok := m.HeldEffectApprovals(s.id); ok {
		t.Fatal("answered after the watcher closed")
	}
}
