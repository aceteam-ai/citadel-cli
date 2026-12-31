package platform

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// signalsCaller is a fake CDP endpoint for the page-signals read.
type signalsCaller struct {
	frameURL  string
	text      string
	pw        bool
	failOn    string
	calls     []string
	evalParam map[string]any
	// loader is the root frame's loaderId; worlds counts created worlds and
	// numbers their context ids.
	loader string
	worlds int
	// hook runs when a method arrives, before it is answered.
	hook func(method string)
}

func (f *signalsCaller) Call(method string, params map[string]any) (map[string]any, error) {
	f.calls = append(f.calls, method)
	if f.hook != nil {
		f.hook(method)
	}
	if method == f.failOn {
		return nil, errors.New("boom")
	}
	switch method {
	case "Page.getFrameTree":
		u := f.frameURL
		if u == "" {
			u = "https://x.example/"
		}
		return frameTreeResult([]fakeFrame{{ID: "R", URL: u, LoaderID: f.loader}}), nil
	case "Page.createIsolatedWorld":
		f.worlds++
		return map[string]any{"executionContextId": float64(6 + f.worlds)}, nil
	case "Runtime.evaluate":
		f.evalParam = params
		return map[string]any{"result": map[string]any{"value": map[string]any{"t": f.text, "p": f.pw}}}, nil
	}
	return map[string]any{}, nil
}

func TestPageSignalsUseIsolatedWorld(t *testing.T) {
	f := &signalsCaller{text: "Sign in\n\nJoin now to see", pw: true}
	sig, ok := readPageSignalsOn(f, nil)
	if !ok || sig.Text != "Sign in Join now to see" || !sig.PasswordField {
		t.Fatalf("sig=%+v ok=%v", sig, ok)
	}
	if f.evalParam["contextId"] != 7 {
		t.Fatalf("evaluate ran outside the isolated world: %v", f.evalParam)
	}
	order := strings.Join(f.calls, ",")
	if order != "Page.getFrameTree,Page.createIsolatedWorld,Runtime.evaluate" {
		t.Fatalf("calls = %s", order)
	}
}

func TestPageSignalsBound(t *testing.T) {
	long := strings.Repeat("word \n\t ", 2000) + "\x00\x07tail"
	got := CollapsePageText(long)
	if n := len([]rune(got)); n > MaxCobrowsePageTextRunes {
		t.Fatalf("len %d", n)
	}
	if strings.ContainsAny(got, "\n\t\x00\x07") || strings.Contains(got, "  ") {
		t.Fatalf("not collapsed: %q", got[:40])
	}
	if got := CollapsePageText("  a\x00b   c\r\nd  "); got != "ab c d" {
		t.Fatalf("got %q", got)
	}
	multi := strings.Repeat("é", 3000)
	if n := len([]rune(CollapsePageText(multi))); n != MaxCobrowsePageTextRunes {
		t.Fatalf("multibyte len %d", n)
	}
	f := &signalsCaller{text: long}
	sig, ok := readPageSignalsOn(f, nil)
	if !ok || len([]rune(sig.Text)) > MaxCobrowsePageTextRunes {
		t.Fatalf("len %d ok=%v", len([]rune(sig.Text)), ok)
	}
}

func TestPageSignalsFailureOmits(t *testing.T) {
	for _, m := range []string{"Page.getFrameTree", "Page.createIsolatedWorld", "Runtime.evaluate"} {
		f := &signalsCaller{text: "x", failOn: m}
		if sig, ok := readPageSignalsOn(f, nil); ok || sig != (PageSignals{}) {
			t.Fatalf("%s: sig=%+v ok=%v", m, sig, ok)
		}
	}
}

// signalsEnv wires a manager with one node-wide session and a fake connection.
func signalsEnv(t *testing.T, f *signalsCaller, gate func(context.Context, pin) error) (*CobrowseSessionManager, *cobrowseSession, *int) {
	t.Helper()
	oldGate, oldConn := pageSignalsGate, pageSignalsConnect
	t.Cleanup(func() { pageSignalsGate, pageSignalsConnect = oldGate, oldConn })
	connects := new(int)
	pageSignalsGate = gate
	pageSignalsConnect = func(ctx context.Context, p pin) (cdpCaller, func(), error) {
		*connects++
		return f, func() {}, nil
	}
	m := newCobrowseSessionManager(t.TempDir(), 2)
	s := &cobrowseSession{id: "cb-1", state: SessionRunning, proc: &cobrowseProc{debugPort: 1, exited: make(chan struct{})}}
	m.sessions[s.id] = s
	return m, s, connects
}

func okGate(context.Context, pin) error { return nil }

func TestWithPageSignalsAttaches(t *testing.T) {
	f := &signalsCaller{text: "Join now to see", pw: true}
	m, _, _ := signalsEnv(t, f, okGate)
	st := m.WithPageSignals(CobrowseSessionStatus{ID: "cb-1", State: SessionRunning})
	if st.PageText != "Join now to see" || st.PasswordField == nil || !*st.PasswordField {
		t.Fatalf("st=%+v", st)
	}
	raw, _ := json.Marshal(st)
	if !strings.Contains(string(raw), `"page_text"`) || !strings.Contains(string(raw), `"password_field":true`) {
		t.Fatalf("json %s", raw)
	}
	f2 := &signalsCaller{text: "hello"}
	m2, _, _ := signalsEnv(t, f2, okGate)
	st = m2.WithPageSignals(CobrowseSessionStatus{ID: "cb-1"})
	raw, _ = json.Marshal(st)
	if !strings.Contains(string(raw), `"password_field":false`) {
		t.Fatalf("false must be reported: %s", raw)
	}
}

func TestWithPageSignalsNothingDuringHandoff(t *testing.T) {
	f := &signalsCaller{text: "secret", pw: true}
	m, s, connects := signalsEnv(t, f, okGate)
	s.explicitHandoff = true
	// The session itself refuses even when the status the caller holds is stale.
	st := m.WithPageSignals(CobrowseSessionStatus{ID: "cb-1", Driver: DriverAI})
	if st.PageText != "" || st.PasswordField != nil || *connects != 0 || len(f.calls) != 0 {
		t.Fatalf("read during handoff: st=%+v connects=%d calls=%v", st, *connects, f.calls)
	}
	st = m.WithPageSignals(CobrowseSessionStatus{ID: "cb-1", Driver: DriverHuman})
	if st.PageText != "" || st.PasswordField != nil || *connects != 0 {
		t.Fatalf("read for a human-driven status: %+v", st)
	}
}

func TestWithPageSignalsNothingForRefusedPage(t *testing.T) {
	for _, gateErr := range []error{ErrPageRefused, ErrTargetChanged} {
		f := &signalsCaller{text: "x", pw: true}
		m, _, connects := signalsEnv(t, f, func(context.Context, pin) error { return gateErr })
		st := m.WithPageSignals(CobrowseSessionStatus{ID: "cb-1"})
		if st.PageText != "" || st.PasswordField != nil || *connects != 0 || len(f.calls) != 0 {
			t.Fatalf("%v: read a refused page: %+v", gateErr, st)
		}
	}
}

func TestWithPageSignalsNotForTrackingOrPending(t *testing.T) {
	f := &signalsCaller{text: "x", pw: true}
	m, s, connects := signalsEnv(t, f, okGate)
	// A tracking pin that would succeed: the skip, not a failed pin, must
	// be what prevents the read.
	oldPin := pageSignalsPin
	t.Cleanup(func() { pageSignalsPin = oldPin })
	pins := 0
	pageSignalsPin = func(*cobrowseSession, context.Context) (pin, error) {
		pins++
		return pin{port: 1}, nil
	}
	s.tracking = true
	if st := m.WithPageSignals(CobrowseSessionStatus{ID: "cb-1"}); st.PageText != "" || st.PasswordField != nil {
		t.Fatalf("tracking session reported signals: %+v", st)
	}
	if pins != 0 {
		t.Fatalf("tracking session was pinned %d times", pins)
	}
	s.tracking = false
	if st := m.WithPageSignals(CobrowseSessionStatus{ID: "cb-1", FirstLoad: FirstLoadPending}); st.PasswordField != nil {
		t.Fatalf("pending first load reported signals: %+v", st)
	}
	if st := m.WithPageSignals(CobrowseSessionStatus{ID: "gone"}); st.PasswordField != nil {
		t.Fatal("unknown session")
	}
	if *connects != 0 {
		t.Fatalf("connects = %d", *connects)
	}
}

func TestWithPageSignalsFailureOmits(t *testing.T) {
	f := &signalsCaller{text: "x", failOn: "Runtime.evaluate"}
	m, _, _ := signalsEnv(t, f, okGate)
	st := m.WithPageSignals(CobrowseSessionStatus{ID: "cb-1", URL: "https://x.example/"})
	if st.PageText != "" || st.PasswordField != nil || st.URL == "" {
		t.Fatalf("st=%+v", st)
	}
}

func TestPageSignalsNotInRegistryRecord(t *testing.T) {
	raw, _ := json.Marshal(sessionRecord{})
	if strings.Contains(string(raw), "page_text") || strings.Contains(string(raw), "password") {
		t.Fatalf("record carries page signals: %s", raw)
	}
}

// handoffAt hands the session to a human when the named phase is reached.
func TestWithPageSignalsHandoffDuringEachPhase(t *testing.T) {
	for _, phase := range []string{"connect", "Page.getFrameTree", "Page.createIsolatedWorld", "Runtime.evaluate"} {
		f := &signalsCaller{text: "secret", pw: true}
		m, s, _ := signalsEnv(t, f, okGate)
		flip := func() {
			s.mu.Lock()
			s.explicitHandoff = true
			s.mu.Unlock()
		}
		if phase == "connect" {
			inner := pageSignalsConnect
			pageSignalsConnect = func(ctx context.Context, p pin) (cdpCaller, func(), error) {
				flip()
				return inner(ctx, p)
			}
		} else {
			f.hook = func(method string) {
				if method == phase {
					flip()
				}
			}
		}
		st := m.WithPageSignals(CobrowseSessionStatus{ID: "cb-1"})
		if st.PageText != "" || st.PasswordField != nil {
			t.Fatalf("%s: handoff still returned signals: %+v", phase, st)
		}
		// The fence right after the phase must stop the read: the phase's own
		// method is the last one sent, and a handoff at connect sends nothing.
		// A later fence cannot mask a missing one here.
		if phase == "connect" {
			if len(f.calls) != 0 {
				t.Fatalf("connect: CDP calls after the handoff: %v", f.calls)
			}
			continue
		}
		if len(f.calls) == 0 || f.calls[len(f.calls)-1] != phase {
			t.Fatalf("%s: CDP calls after the handoff: %v", phase, f.calls)
		}
	}
}

// A handoff during the evaluate on a cached world is also the last call.
func TestWithPageSignalsHandoffOnCachedWorld(t *testing.T) {
	f := &signalsCaller{text: "secret", loader: "L1"}
	m, s, _ := signalsEnv(t, f, okGate)
	if st := m.WithPageSignals(CobrowseSessionStatus{ID: "cb-1"}); st.PasswordField == nil {
		t.Fatalf("warm-up read failed: %+v", st)
	}
	for _, phase := range []string{"Page.getFrameTree", "Runtime.evaluate"} {
		f.calls = nil
		f.hook = func(method string) {
			if method == phase {
				s.mu.Lock()
				s.explicitHandoff = true
				s.mu.Unlock()
			}
		}
		if st := m.WithPageSignals(CobrowseSessionStatus{ID: "cb-1"}); st.PageText != "" || st.PasswordField != nil {
			t.Fatalf("%s: handoff still returned signals: %+v", phase, st)
		}
		if len(f.calls) == 0 || f.calls[len(f.calls)-1] != phase {
			t.Fatalf("%s: CDP calls after the handoff: %v", phase, f.calls)
		}
		s.mu.Lock()
		s.explicitHandoff = false
		s.mu.Unlock()
	}
}

func countCalls(calls []string, method string) int {
	n := 0
	for _, c := range calls {
		if c == method {
			n++
		}
	}
	return n
}

func TestWithPageSignalsCachesIsolatedWorld(t *testing.T) {
	f := &signalsCaller{text: "hello", loader: "L1"}
	m, s, _ := signalsEnv(t, f, okGate)
	read := func() CobrowseSessionStatus { return m.WithPageSignals(CobrowseSessionStatus{ID: "cb-1"}) }

	for i := 0; i < 3; i++ {
		if st := read(); st.PageText != "hello" {
			t.Fatalf("read %d: %+v", i, st)
		}
	}
	if f.worlds != 1 || f.evalParam["contextId"] != 7 {
		t.Fatalf("same document: worlds=%d ctx=%v", f.worlds, f.evalParam["contextId"])
	}

	// A navigation (new loaderId) gets a fresh world.
	f.loader = "L2"
	if st := read(); st.PageText != "hello" || f.worlds != 2 || f.evalParam["contextId"] != 8 {
		t.Fatalf("after navigation: st=%+v worlds=%d ctx=%v", st, f.worlds, f.evalParam["contextId"])
	}

	// A gone context: the read omits the fields, is not retried and never
	// falls back to the main world. The next read creates a new world.
	f.calls = nil
	f.failOn = "Runtime.evaluate"
	if st := read(); st.PageText != "" || st.PasswordField != nil {
		t.Fatalf("gone context still reported: %+v", st)
	}
	if countCalls(f.calls, "Runtime.evaluate") != 1 || countCalls(f.calls, "Page.createIsolatedWorld") != 0 {
		t.Fatalf("gone context retried: %v", f.calls)
	}
	s.signalsWorld.mu.Lock()
	kept := s.signalsWorld.id
	s.signalsWorld.mu.Unlock()
	if kept != 0 {
		t.Fatal("the gone context was kept")
	}
	f.failOn = ""
	if st := read(); st.PageText != "hello" || f.worlds != 3 || f.evalParam["contextId"] != 9 {
		t.Fatalf("after a gone context: st=%+v worlds=%d", st, f.worlds)
	}
	if ctx, ok := f.evalParam["contextId"].(int); !ok || ctx == 0 {
		t.Fatalf("evaluate ran outside an isolated world: %v", f.evalParam)
	}
}

// A different target never reuses another target's world.
func TestWithPageSignalsCacheKeyedByTarget(t *testing.T) {
	f := &signalsCaller{text: "hello", loader: "L1"}
	m, _, _ := signalsEnv(t, f, okGate)
	oldPin := pageSignalsPin
	t.Cleanup(func() { pageSignalsPin = oldPin })
	id := "T1"
	pageSignalsPin = func(*cobrowseSession, context.Context) (pin, error) {
		return pin{port: 1, id: id, ws: "ws://" + id}, nil
	}
	m.WithPageSignals(CobrowseSessionStatus{ID: "cb-1"})
	m.WithPageSignals(CobrowseSessionStatus{ID: "cb-1"})
	id = "T2"
	m.WithPageSignals(CobrowseSessionStatus{ID: "cb-1"})
	if f.worlds != 2 {
		t.Fatalf("worlds=%d, want one per target", f.worlds)
	}
}

// Without a loaderId the document cannot be told apart, so nothing is cached.
func TestPageSignalsNoLoaderNoCache(t *testing.T) {
	f := &signalsCaller{text: "hello"}
	var cache formSnapshotWorld
	for i := 0; i < 2; i++ {
		if _, ok := readPageSignalsCachedOn(f, nil, &cache, "t"); !ok {
			t.Fatal("read failed")
		}
	}
	if f.worlds != 2 {
		t.Fatalf("worlds=%d", f.worlds)
	}
}

func TestPageSignalsScriptCapsInPageAndHugeTextIsBounded(t *testing.T) {
	if !strings.Contains(pageSignalsScript, "slice(0, 32768)") {
		t.Fatal("the page script no longer caps the text in the page")
	}
	f := &signalsCaller{text: strings.Repeat("ab ", 1<<20)}
	sig, ok := readPageSignalsOn(f, nil)
	if !ok || len([]rune(sig.Text)) != MaxCobrowsePageTextRunes {
		t.Fatalf("len=%d ok=%v", len([]rune(sig.Text)), ok)
	}
}

func TestCollapsePageTextStripsFormatCharacters(t *testing.T) {
	if got := CollapsePageText("a\u200bb\u202ec\ufeffd\ufe0e\U000e0100"); got != "abcd" {
		t.Fatalf("got %q", got)
	}
}

type blockingCaller struct{ ctx context.Context }

func (b blockingCaller) Call(string, map[string]any) (map[string]any, error) {
	<-b.ctx.Done()
	return nil, b.ctx.Err()
}

func TestWithPageSignalsBudgetOmits(t *testing.T) {
	f := &signalsCaller{}
	m, _, _ := signalsEnv(t, f, okGate)
	old := cobrowseReportReserve
	cobrowseReportReserve = 50 * time.Millisecond
	t.Cleanup(func() { cobrowseReportReserve = old })
	pageSignalsConnect = func(ctx context.Context, p pin) (cdpCaller, func(), error) {
		return blockingCaller{ctx}, func() {}, nil
	}
	// Fail fast rather than through the test-timeout panic if the budget
	// is ever removed.
	done := make(chan CobrowseSessionStatus, 1)
	go func() { done <- m.WithPageSignals(CobrowseSessionStatus{ID: "cb-1"}) }()
	select {
	case st := <-done:
		if st.PageText != "" || st.PasswordField != nil {
			t.Fatalf("st=%+v", st)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the read outlived its budget")
	}
}
