package platform_test

// The co-browse stream's agent-activity signal must come from the real session
// manager, not from a fake Session (citadel-cli#1631). These tests run actual
// agent and viewer-only manager actions against the fake DevTools fixture and
// read the signal through the production stream adapter.

import (
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/cobrowsestream"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

func streamActivity(t *testing.T, m *platform.CobrowseSessionManager) cobrowsestream.SessionActivity {
	t.Helper()
	act, ok := cobrowsestream.NewManagerSessionFrom(m).(cobrowsestream.SessionActivity)
	if !ok {
		t.Fatal("the production manager adapter does not report session activity")
	}
	return act
}

func TestCobrowseStreamActivityRecordsAgentAction(t *testing.T) {
	f := platform.NewDispatchFixture(t, false)
	m := f.Manager
	st, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	act := streamActivity(t, m)
	if at, ok := act.LastActionAt(st.ID); ok {
		t.Fatalf("a session with no action already reports one at %v", at)
	}

	before := time.Now()
	if _, err := m.Click(st.ID, "button", nil, nil); err != nil {
		t.Fatalf("agent click: %v", err)
	}
	at, ok := act.LastActionAt(st.ID)
	if !ok {
		t.Fatal("an agent action was not recorded")
	}
	if at.Before(before) || time.Since(at) > time.Minute {
		t.Fatalf("recorded action time %v is not recent (click started at %v)", at, before)
	}
	if _, ok := act.LastActionAt("cb-unknown"); ok {
		t.Fatal("an unknown session reports an agent action")
	}
}

func TestCobrowseStreamActivityIgnoresViewerOnlyAction(t *testing.T) {
	f := platform.NewDispatchFixture(t, false)
	m := f.Manager
	st, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Handoff(st.ID); err != nil {
		t.Fatalf("handoff: %v", err)
	}
	if _, err := m.NavigateAsHuman(st.ID, "https://app.test/other"); err != nil {
		t.Fatalf("viewer navigate: %v", err)
	}
	act := streamActivity(t, m)
	if at, ok := act.LastActionAt(st.ID); ok {
		t.Fatalf("a viewer-only action was recorded as an agent action at %v", at)
	}
}
