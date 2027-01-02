package platform

import (
	"strings"
	"testing"
)

func traceTestSession(t *testing.T) (*CobrowseSessionManager, *cobrowseSession, string) {
	t.Helper()
	f := &fakeLauncher{}
	f.install(t)
	m := newCobrowseSessionManager(trustedBaseDir(t), 1)
	st, err := m.StartSession("")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { _ = m.Stop(st.ID) })
	return m, m.sessions[st.ID], st.ID
}

func TestHandoffTraceDefaultAndRetryStayOff(t *testing.T) {
	m, s, id := traceTestSession(t)
	if _, err := m.Handoff(id); err != nil {
		t.Fatal(err)
	}
	// A retry cannot turn an unrecorded handoff into an opted-in one.
	if _, err := m.handoff(id, true); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	accepted := s.appendHandoffTraceLocked("click", "", "button")
	trace := s.handoffTrace
	s.mu.Unlock()
	if accepted || trace != nil {
		t.Fatal("ordinary handoff recorded a human event")
	}
}

func TestHandoffTraceBoundedRedactedAndEndsOnResume(t *testing.T) {
	m, s, id := traceTestSession(t)
	if _, err := m.handoff(id, true); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	trace := s.handoffTrace
	if trace == nil || !trace.active {
		s.mu.Unlock()
		t.Fatal("explicit opt-in did not start capture")
	}
	if !s.appendHandoffTraceLocked("navigation", "https://example.test/private?token=secret", "") ||
		!s.appendHandoffTraceLocked("click", "", "button") {
		s.mu.Unlock()
		t.Fatal("valid metadata was refused")
	}
	for _, input := range [][3]string{
		{"navigation", "data:text/plain,secret", ""},
		{"navigation", "https://user:pass@example.test/path", ""},
		{"click", "", "password:secret"},
		{"type", "", "input"},
	} {
		if s.appendHandoffTraceLocked(input[0], input[1], input[2]) {
			s.mu.Unlock()
			t.Fatalf("accepted unsafe event %q", input[0])
		}
	}
	for len(trace.events) < maxHandoffTraceEvents {
		if !s.appendHandoffTraceLocked("click", "", "link") {
			s.mu.Unlock()
			t.Fatal("trace filled before its bound")
		}
	}
	if s.appendHandoffTraceLocked("click", "", "link") {
		s.mu.Unlock()
		t.Fatal("trace exceeded its event bound")
	}
	first, second := trace.events[0], trace.events[1]
	s.mu.Unlock()
	if first.kind != "navigation" || first.origin != "https://example.test" || first.at.IsZero() ||
		second.kind != "click" || second.targetKind != "button" || second.at.Before(first.at) {
		t.Fatalf("unexpected ordered metadata: %+v, %+v", first, second)
	}
	if strings.Contains(first.origin, "private") || strings.Contains(first.origin, "secret") {
		t.Fatal("URL path or query reached the trace")
	}
	if _, err := m.Resume(id); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	accepted := s.appendHandoffTraceLocked("click", "", "button")
	active := trace.active
	s.mu.Unlock()
	if accepted || active {
		t.Fatal("capture continued after resume")
	}
}

func TestHandoffTraceEndsOnStop(t *testing.T) {
	m, s, id := traceTestSession(t)
	if _, err := m.handoff(id, true); err != nil {
		t.Fatal(err)
	}
	trace := s.handoffTrace
	if err := m.Stop(id); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	active := trace.active
	accepted := s.appendHandoffTraceLocked("click", "", "button")
	s.mu.Unlock()
	if active || accepted {
		t.Fatal("capture continued after stop")
	}
}
