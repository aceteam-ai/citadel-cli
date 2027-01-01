package platform

import (
	"errors"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/effectguard"
)

func armedEffectSession(t *testing.T) *cobrowseSession {
	t.Helper()
	table, err := effectguard.NewHeldTable("test")
	if err != nil {
		t.Fatal(err)
	}
	w := &effectWatcher{table: table}
	w.armed.Store(true)
	return &cobrowseSession{id: "test", effectWanted: true, effectWatcher: w, generation: 1}
}

func TestEffectGuardRefusesHostWithoutExternalProtocolProof(t *testing.T) {
	previous := externalProtocolLaunchProven
	externalProtocolLaunchProven = func() bool { return false }
	t.Cleanup(func() { externalProtocolLaunchProven = previous })
	f := &fakeLauncher{}
	f.install(t)
	m := newCobrowseSessionManager(trustedBaseDir(t), 1)
	sites := map[string]struct{}{"https://example.com": {}}
	if _, err := m.StartSessionWithEffectGuard("https://example.com", nil, sites); !errors.Is(err, ErrExternalProtocolProofRequired) || !errors.Is(err, ErrSessionNotLaunched) {
		t.Fatalf("unproven host start = %v", err)
	}
	if _, err := m.StartSessionWithDownloadDeny("https://example.com", nil, sites, 0, 0); !errors.Is(err, ErrExternalProtocolProofRequired) || !errors.Is(err, ErrSessionNotLaunched) {
		t.Fatalf("unproven download-deny start = %v", err)
	}
	if _, err := m.StartSessionWithEffectStandby("https://example.com", nil, false, 0, 0); !errors.Is(err, ErrExternalProtocolProofRequired) || !errors.Is(err, ErrSessionNotLaunched) {
		t.Fatalf("unproven standby start = %v", err)
	}
	if f.n != 0 {
		t.Fatalf("unproven host launched %d browsers", f.n)
	}
}

func TestEffectGuardRefusesOffSiteStartURL(t *testing.T) {
	previous := externalProtocolLaunchProven
	externalProtocolLaunchProven = func() bool { return true }
	t.Cleanup(func() { externalProtocolLaunchProven = previous })
	f := &fakeLauncher{}
	f.install(t)
	m := newCobrowseSessionManager(trustedBaseDir(t), 1)
	sites := map[string]struct{}{"https://example.com": {}}
	for _, start := range []string{"https://other.example.org/", "http://example.com/", "https://example.com.evil.test/"} {
		if _, err := m.StartSessionWithEffectGuard(start, nil, sites); !errors.Is(err, ErrEffectStartOffSite) || !errors.Is(err, ErrSessionNotLaunched) {
			t.Fatalf("off-site start %q = %v", start, err)
		}
		if _, err := m.StartSessionWithDownloadDeny(start, nil, sites, 0, 0); !errors.Is(err, ErrEffectStartOffSite) || !errors.Is(err, ErrSessionNotLaunched) {
			t.Fatalf("off-site download-deny start %q = %v", start, err)
		}
	}
	if f.n != 0 {
		t.Fatalf("off-site start launched %d browsers", f.n)
	}
}

func TestCheckEffectStartURL(t *testing.T) {
	sites := map[string]struct{}{"https://example.com": {}}
	for _, ok := range []string{"", "about:blank", "https://example.com/", "https://www.example.com/a?b=c", "HTTPS://Example.com/"} {
		if err := checkEffectStartURL(ok, sites); err != nil {
			t.Errorf("checkEffectStartURL(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"https://example.org/", "http://example.com/", "file:///etc/passwd", "https://example.com.evil.test/"} {
		if err := checkEffectStartURL(bad, sites); !errors.Is(err, ErrEffectStartOffSite) {
			t.Errorf("checkEffectStartURL(%q) = %v", bad, err)
		}
	}
	if err := checkEffectStartURL("https://example.org/", nil); err != nil {
		t.Errorf("unguarded start checked: %v", err)
	}
}

// Each supported host reports proof after its native external-protocol
// fixture. Other hosts stay refused.
func TestEffectGuardExternalProtocolProofByHost(t *testing.T) {
	want := runtime.GOOS == "linux" || runtime.GOOS == "windows" || runtime.GOOS == "darwin"
	if got := externalProtocolLaunchProven(); got != want {
		t.Fatalf("%s external-protocol proof = %v, want %v", runtime.GOOS, got, want)
	}
}

func TestEffectActionApprovalRequiresArmedGuard(t *testing.T) {
	s := &cobrowseSession{effectWanted: true}
	if err := s.beginEffectAction(""); !errors.Is(err, ErrEffectGuardUnavailable) {
		t.Fatalf("unarmed action error = %v", err)
	}
	s = armedEffectSession(t)
	if st, _ := s.statusBase(); !st.EffectGuardArmed {
		t.Fatal("armed guard missing from status")
	}
	s.effectGap = true
	if err := s.beginEffectAction("effect_guard"); !errors.Is(err, ErrEffectGuardUnavailable) {
		t.Fatalf("coverage gap error = %v", err)
	}
	s = &cobrowseSession{}
	if err := s.beginEffectAction("effect_guard"); !errors.Is(err, ErrEffectGuardUnavailable) {
		t.Fatalf("opt-out action error = %v", err)
	}
}

func TestEffectActionApprovalRefusesBeforeCallback(t *testing.T) {
	m := newCobrowseSessionManager(filepath.Join(t.TempDir(), "sessions"), 1)
	s := &cobrowseSession{id: "test", effectWanted: true}
	m.mu.Lock()
	m.sessions[s.id] = s
	m.mu.Unlock()
	called := false
	err := m.WithEffectActionApproval(s.id, "", "", func() error { called = true; return nil })
	if !errors.Is(err, ErrEffectGuardUnavailable) || called {
		t.Fatalf("unarmed job dispatched: called=%v err=%v", called, err)
	}
}

func TestEffectActionApprovalRefusesPendingEffect(t *testing.T) {
	s := armedEffectSession(t)
	_, err := s.effectWatcher.table.Hold(effectguard.PausedRequest{SessionID: "cdp", RequestID: "request"},
		effectguard.RequestFacts{Method: "POST", URL: "https://example.com/submit"}, nil, s.generation, time.Now(), true)
	if err != nil {
		t.Fatal(err)
	}
	for _, approval := range []string{"", "human"} {
		if err := s.beginEffectAction(approval); !errors.Is(err, ErrEffectPending) {
			t.Fatalf("approval %q with pending effect = %v", approval, err)
		}
	}
}

func TestEffectHumanApprovalHasBoundedPassWindow(t *testing.T) {
	s := armedEffectSession(t)
	if err := s.beginEffectAction("human"); err != nil {
		t.Fatal(err)
	}
	s.noteEffectDispatch()
	if !time.Now().Before(s.effectHumanUntil) {
		t.Fatal("human action did not open a pass window")
	}
	s.endEffectAction()
	if err := s.beginEffectAction(""); err != nil {
		t.Fatal(err)
	}
	if !s.effectHumanUntil.IsZero() {
		t.Fatal("next unapproved action inherited the human pass window")
	}
	s.endEffectAction()
}

func TestEffectHumanPassWindowExpiresAndNeverPassesRefusals(t *testing.T) {
	now := time.Now()
	until := now.Add(effectAttributionWindow)
	if !passHumanApprovedEffect(false, until, now.Add(time.Millisecond), effectguard.Hold) {
		t.Fatal("immediate human-approved effect was held")
	}
	if passHumanApprovedEffect(false, until, until, effectguard.Hold) {
		t.Fatal("effect at pass-window boundary escaped")
	}
	if passHumanApprovedEffect(false, until, now.Add(30*time.Second), effectguard.Hold) {
		t.Fatal("late timer effect escaped")
	}
	if passHumanApprovedEffect(true, until, now, effectguard.Refuse) {
		t.Fatal("human control bypassed an unconditional refusal")
	}
}
