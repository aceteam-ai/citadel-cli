package platform

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// fillFake is an editFake that also answers the select and checkbox scripts and
// records them as steps.
type fillFake struct {
	*editFake
	fmu      sync.Mutex
	selectV  map[string]any
	checkV   map[string]any
	fillHook func(step string)
}

func newFillFake(t *testing.T, mutate ...func(*latencyCDP)) (*fillFake, *CobrowseSessionManager, string) {
	t.Helper()
	return newFillFakeOn(t, newBudgetSession, mutate...)
}

func newFillFakeOn(t *testing.T, build func(*testing.T, *latencyCDP) (*CobrowseSessionManager, string), mutate ...func(*latencyCDP)) (*fillFake, *CobrowseSessionManager, string) {
	t.Helper()
	e, m, id := newEditFakeOn(t, build, mutate...)
	ff := &fillFake{editFake: e, selectV: map[string]any{"ok": true, "tag": "select"}, checkV: map[string]any{"ok": true, "tag": "input"}}
	f := e.latencyCDP
	f.mu.Lock()
	prevEval := f.evalHook
	f.evalHook = func(expr string) (any, bool) {
		ff.fmu.Lock()
		defer ff.fmu.Unlock()
		switch {
		case strings.Contains(expr, "/*fill:select*/"):
			return ff.selectV, true
		case strings.Contains(expr, "/*fill:checkbox*/"):
			return ff.checkV, true
		}
		return prevEval(expr)
	}
	prevCall := f.onCall
	f.onCall = func(method string, params map[string]any) {
		prevCall(method, params)
		if method != "Runtime.evaluate" {
			return
		}
		expr, _ := params["expression"].(string)
		for _, k := range []string{"select", "checkbox"} {
			if strings.Contains(expr, "/*fill:"+k+"*/") {
				e.mu.Lock()
				e.steps = append(e.steps, "fill:"+k)
				e.mu.Unlock()
				ff.fmu.Lock()
				hook := ff.fillHook
				ff.fmu.Unlock()
				if hook != nil {
					hook(k)
				}
			}
		}
	}
	f.mu.Unlock()
	return ff, m, id
}

func multiFieldForm(secret string) []FillField {
	return []FillField{
		{Kind: FillText, Selector: "#name", Value: secret, Clear: true},
		{Kind: FillSelect, Selector: "#country", Value: secret},
		{Kind: FillCheckbox, Selector: "#terms", Checked: true},
		{Kind: FillText, Selector: "#notes", Value: secret},
	}
}

func TestFillMultiFieldFormRunsInOrderOnOneConnection(t *testing.T) {
	const secret = "SYNTHETIC-FILL-SECRET-2554"
	ff, m, id := newFillFake(t)
	dials := ff.dials.Load()
	res, err := m.Fill(id, multiFieldForm(secret), FillOptions{StopOnError: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := ff.dials.Load() - dials; got != 1 {
		t.Fatalf("dials = %d, want one connection for the whole batch", got)
	}
	want := "edit:focus,edit:select,edit:verify,insert,edit:match,fill:select,fill:checkbox,edit:focus,edit:verify,insert"
	if got := ff.got(); got != want {
		t.Fatalf("steps = %s", got)
	}
	if res.Outcome != FillOutcomeFilled || res.FilledCount != 4 || res.TotalCount != 4 || res.StoppedReason != "" {
		t.Fatalf("result = %+v", res)
	}
	tags := []string{"input", "select", "input", "input"}
	for i, r := range res.Results {
		if r.Index != i || r.Status != FillStatusFilled || r.ErrorCode != "" || r.MatchedTag != tags[i] || r.Unconfirmed {
			t.Fatalf("field %d = %+v", i, r)
		}
	}
	if res.Status.Done == nil || !*res.Status.Done || res.Status.Title != "t" {
		t.Fatalf("status = %+v", res.Status)
	}
	out, _ := json.Marshal(res)
	st, _ := json.Marshal(res.Status)
	if strings.Contains(string(out)+string(st), secret) {
		t.Fatal("a field value reached the result")
	}
}

func TestFillStopOnErrorSkipsTheRestAndKeepsFilledFields(t *testing.T) {
	ff, m, id := newFillFake(t)
	ff.selectV = map[string]any{"error": "option_not_found"}
	res, err := m.Fill(id, multiFieldForm("v"), FillOptions{StopOnError: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != FillOutcomePartial || res.FilledCount != 1 || res.StoppedReason != "option_not_found" {
		t.Fatalf("result = %+v", res)
	}
	want := []string{FillStatusFilled, FillStatusFailed, FillStatusSkipped, FillStatusSkipped}
	for i, r := range res.Results {
		if r.Status != want[i] {
			t.Fatalf("field %d = %+v", i, r)
		}
	}
	if r := res.Results[1]; r.ErrorCode != "option_not_found" || r.Error != "no enabled option matches" || r.Dispatched {
		t.Fatalf("failed field = %+v", r)
	}
	if strings.Count(ff.got(), "insert") != 1 || strings.Contains(ff.got(), "fill:checkbox") {
		t.Fatalf("steps after the failure: %s", ff.got())
	}
}

func TestFillContinuesPastAFailureWithoutStopOnError(t *testing.T) {
	ff, m, id := newFillFake(t)
	ff.selectV = map[string]any{"error": "page-chosen text that must not pass through"}
	res, err := m.Fill(id, multiFieldForm("v"), FillOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != FillOutcomePartial || res.FilledCount != 3 || res.StoppedReason != "" {
		t.Fatalf("result = %+v", res)
	}
	if r := res.Results[1]; r.Status != FillStatusFailed || r.ErrorCode != "refused" {
		t.Fatalf("unknown page code must map to refused: %+v", r)
	}
	if res.Results[3].Status != FillStatusFilled {
		t.Fatalf("later field = %+v", res.Results[3])
	}
}

func TestFillNothingFilledIsFailed(t *testing.T) {
	ff, m, id := newFillFake(t)
	ff.selectV = map[string]any{"error": "not_found"}
	res, err := m.Fill(id, []FillField{{Kind: FillSelect, Selector: "#a", Value: "x"}, {Kind: FillSelect, Selector: "#b", Value: "y"}}, FillOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != FillOutcomeFailed || res.FilledCount != 0 || res.Status.Done == nil || *res.Status.Done {
		t.Fatalf("result = %+v", res)
	}
}

func TestFillValidationRefusalSendsNothing(t *testing.T) {
	ff, m, id := newFillFake(t)
	calls := func() int {
		ff.latencyCDP.mu.Lock()
		defer ff.latencyCDP.mu.Unlock()
		return len(ff.latencyCDP.methods)
	}
	before := calls()
	cases := [][]FillField{
		nil,
		make([]FillField, MaxCobrowseFillFields+1),
		{{Kind: FillText, Selector: "", Value: "x"}},
		{{Kind: FillText, Selector: strings.Repeat("a", MaxCobrowseSelectorLen+1), Value: "x"}},
		{{Kind: FillText, Selector: "#a", Value: strings.Repeat("x", MaxCobrowseFillTextRunes+1)}},
		{{Kind: FillText, Selector: "#a"}},
		{{Kind: FillSelect, Selector: "#a", ByLabel: true}},
		{{Kind: FillCheckbox, Selector: "#a", Value: "x"}},
		{{Kind: "radio", Selector: "#a"}},
	}
	for i, fields := range cases {
		_, err := m.Fill(id, fields, FillOptions{})
		var fe *FillFieldError
		if !errors.As(err, &fe) {
			t.Fatalf("case %d: err = %v", i, err)
		}
	}
	if after := calls(); after != before {
		t.Fatalf("a refused batch sent %d CDP calls", after-before)
	}
}

// A browser sign-in page reached during the batch reports no title.
func TestFillReadBackBlanksAnInterstitialTitle(t *testing.T) {
	ff, m, id := newFillFake(t)
	ff.latencyCDP.mu.Lock()
	ff.latencyCDP.url = "chrome://signin-email-confirmation/"
	ff.latencyCDP.mu.Unlock()
	res, err := m.Fill(id, []FillField{{Kind: FillCheckbox, Selector: "#a", Checked: true}}, FillOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status.Interstitial == "" || res.Status.Title != "" {
		t.Fatalf("status = %+v", res.Status)
	}
}

func TestFillHandoffBetweenFieldsStopsTheBatch(t *testing.T) {
	ff, m, id := newFillFake(t)
	ff.fillHook = func(step string) {
		if step == "select" {
			forceHandoff(m, id)
		}
	}
	res, err := m.Fill(id, multiFieldForm("v"), FillOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.StoppedReason != "handed_off" || res.Outcome != FillOutcomePartial {
		t.Fatalf("result = %+v", res)
	}
	if res.Results[2].Status != FillStatusFailed || res.Results[2].ErrorCode != "handed_off" || res.Results[3].Status != FillStatusSkipped {
		t.Fatalf("results = %+v", res.Results)
	}
	if strings.Contains(ff.got(), "fill:checkbox") || strings.Count(ff.got(), "insert") != 1 {
		t.Fatalf("acted after the handoff: %s", ff.got())
	}
}

func setFillEffectGap(m *CobrowseSessionManager, id string) {
	m.mu.Lock()
	s := m.sessions[id]
	m.mu.Unlock()
	s.mu.Lock()
	s.effectWanted, s.effectGap = true, true
	s.mu.Unlock()
}

func TestFillEffectGapBetweenFieldsStopsBeforeNextDispatch(t *testing.T) {
	ff, m, id := newFillFake(t)
	ff.fillHook = func(step string) {
		if step == "select" {
			setFillEffectGap(m, id)
		}
	}
	fields := []FillField{{Kind: FillSelect, Selector: "#a", Value: "x"}, {Kind: FillCheckbox, Selector: "#b", Checked: true}, {Kind: FillSelect, Selector: "#c", Value: "y"}}
	res, err := m.Fill(id, fields, FillOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != FillOutcomePartial || res.StoppedReason != "effect_guard_gap" || res.Results[0].Status != FillStatusFilled || res.Results[1].ErrorCode != "effect_guard_gap" || res.Results[1].Dispatched || res.Results[2].Status != FillStatusSkipped {
		t.Fatalf("result = %+v", res)
	}
	if strings.Contains(ff.got(), "fill:checkbox") || strings.Count(ff.got(), "fill:select") != 1 {
		t.Fatalf("acted after the gap: %s", ff.got())
	}
}

func TestFillEffectGapBeforeFirstFieldReturnsRefusal(t *testing.T) {
	ff, m, id := newFillFake(t)
	ff.latencyCDP.mu.Lock()
	prev := ff.latencyCDP.onCall
	var once sync.Once
	ff.latencyCDP.onCall = func(method string, params map[string]any) {
		prev(method, params)
		if method == "Page.getFrameTree" {
			once.Do(func() { setFillEffectGap(m, id) })
		}
	}
	ff.latencyCDP.mu.Unlock()
	if _, err := m.Fill(id, []FillField{{Kind: FillCheckbox, Selector: "#a", Checked: true}}, FillOptions{}); !errors.Is(err, ErrEffectGuardGap) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(ff.got(), "fill:checkbox") {
		t.Fatalf("acted after the gap: %s", ff.got())
	}
}

func TestFillEffectGapDuringTextPreparationStopsBeforeInsert(t *testing.T) {
	ff, m, id := newFillFake(t)
	ff.latencyCDP.mu.Lock()
	prev := ff.latencyCDP.onCall
	ff.latencyCDP.onCall = func(method string, params map[string]any) {
		prev(method, params)
		if method == "Runtime.callFunctionOn" {
			fn, _ := params["functionDeclaration"].(string)
			if strings.Contains(fn, "/*edit:verify*/") {
				setFillEffectGap(m, id)
			}
		}
	}
	ff.latencyCDP.mu.Unlock()
	res, err := m.Fill(id, []FillField{{Kind: FillText, Selector: "#a", Value: "secret", Clear: true}}, FillOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.StoppedReason != "effect_guard_gap" || res.Results[0].ErrorCode != "effect_guard_gap" {
		t.Fatalf("result = %+v", res)
	}
	if strings.Contains(ff.got(), "insert") {
		t.Fatalf("inserted after the gap: %s", ff.got())
	}
}

func TestFillReadBackDropsPageTitleAfterHandoff(t *testing.T) {
	ff, m, id := newFillFake(t)
	ff.latencyCDP.mu.Lock()
	prev := ff.latencyCDP.onCall
	ff.latencyCDP.onCall = func(method string, params map[string]any) {
		prev(method, params)
		if method == "Runtime.evaluate" {
			expr, _ := params["expression"].(string)
			if strings.Contains(expr, "readyState") {
				forceHandoff(m, id)
			}
		}
	}
	ff.latencyCDP.mu.Unlock()
	res, err := m.Fill(id, []FillField{{Kind: FillCheckbox, Selector: "#a", Checked: true}}, FillOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status.Title != "" || res.Status.Driver != "human" {
		t.Fatalf("status after handoff = %+v", res.Status)
	}
}

func TestFillReadBackDoesNotReconnectAfterHandoff(t *testing.T) {
	ff, m, id := newFillFake(t)
	m.mu.Lock()
	s := m.sessions[id]
	m.mu.Unlock()
	p, err := s.pinActionCtx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	forceHandoff(m, id)
	before := ff.dials.Load()
	st := s.fillReadBack(actionBudget{op: context.Background()}, p, &cdpConn{failed: true})
	if got := ff.dials.Load(); got != before || st.Title != "" {
		t.Fatalf("dials = %d, want %d; status = %+v", got, before, st)
	}
}

func TestFillHandedOffBeforeAnythingIsARefusal(t *testing.T) {
	ff, m, id := newFillFake(t)
	forceHandoff(m, id)
	before := ff.got()
	if _, err := m.Fill(id, multiFieldForm("v"), FillOptions{}); !errors.Is(err, ErrHandedOff) {
		t.Fatalf("err = %v", err)
	}
	if ff.got() != before {
		t.Fatalf("steps = %s", ff.got())
	}
}

func TestFillPageChangeBetweenFieldsStops(t *testing.T) {
	ff, m, id := newFillFake(t)
	// Batch start, field 0's check, then a new document before field 1.
	ff.loaders = []string{"L1", "L1", "L2"}
	fields := []FillField{{Kind: FillSelect, Selector: "#a", Value: "x"}, {Kind: FillCheckbox, Selector: "#b", Checked: true}}
	res, err := m.Fill(id, fields, FillOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Results[0].Status != FillStatusFilled || res.Results[1].ErrorCode != "page_changed" || res.StoppedReason != "page_changed" {
		t.Fatalf("result = %+v", res)
	}
	if strings.Contains(ff.got(), "fill:checkbox") {
		t.Fatalf("acted on the new page: %s", ff.got())
	}
}

func TestFillUnconfirmedReplaceIsFilledButFlagged(t *testing.T) {
	ff, m, id := newFillFake(t)
	ff.matchRes = map[string]any{"match": false}
	res, err := m.Fill(id, []FillField{{Kind: FillText, Selector: "#phone", Value: "5550100", Clear: true}}, FillOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if r := res.Results[0]; r.Status != FillStatusFilled || !r.Unconfirmed || !r.Dispatched {
		t.Fatalf("field = %+v", r)
	}
}

func slowInserts(d time.Duration) func(*latencyCDP) {
	return func(f *latencyCDP) { f.methodDelay = map[string]time.Duration{"Input.insertText": d} }
}

func textFields(n int) []FillField {
	fields := make([]FillField, n)
	for i := range fields {
		fields[i] = FillField{Kind: FillText, Selector: "#f", Value: "x"}
	}
	return fields
}

// A batch longer than the single-action deadline completes inside the budget
// the dispatch gave it.
func TestFillBudgetCoversABatchLongerThanOneAction(t *testing.T) {
	shortBudget(t, 300*time.Millisecond, 200*time.Millisecond)
	ff, m, id := newFillFake(t, slowInserts(150*time.Millisecond))
	start := time.Now()
	res, err := m.Fill(id, textFields(4), FillOptions{Budget: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != FillOutcomeFilled || res.TimedOut {
		t.Fatalf("result = %+v", res)
	}
	if elapsed := time.Since(start); elapsed < 500*time.Millisecond {
		t.Fatalf("elapsed %v: the batch did not outlast one action's deadline", elapsed)
	}
	if n := strings.Count(ff.got(), "insert"); n != 4 {
		t.Fatalf("inserts = %d", n)
	}
}

// Out of time mid-batch: the result still comes back, with the remaining
// fields skipped and nothing retried.
func TestFillDeadlineMidBatchStillReports(t *testing.T) {
	shortBudget(t, 300*time.Millisecond, 200*time.Millisecond)
	ff, m, id := newFillFake(t, slowInserts(150*time.Millisecond))
	res, err := m.Fill(id, textFields(6), FillOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut || res.StoppedReason != "timeout" || res.Outcome != FillOutcomePartial {
		t.Fatalf("result = %+v", res)
	}
	if res.Results[len(res.Results)-1].Status != FillStatusSkipped {
		t.Fatalf("results = %+v", res.Results)
	}
	if n := strings.Count(ff.got(), "insert"); n >= 6 {
		t.Fatalf("inserts = %d", n)
	}
}

func TestStatusAdvertisesBatchFillButNotIdempotency(t *testing.T) {
	_, m, id := newFillFake(t)
	st, ok := m.SessionStatus(id)
	if !ok || st.BatchFill != BatchFillV1 {
		t.Fatalf("batch_fill = %q", st.BatchFill)
	}
	raw, _ := json.Marshal(st)
	if strings.Contains(string(raw), "idempotency") {
		t.Fatalf("status advertises idempotency: %s", raw)
	}
}

// Remotely dispatched sessions track pages, so the fill must work, and be
// advertised, on a tracked session too.
func TestFillOnATrackedSession(t *testing.T) {
	tracked := func(t *testing.T, f *latencyCDP) (*CobrowseSessionManager, string) {
		return newTrackedBudgetSession(t, f, nil)
	}
	ff, m, id := newFillFakeOn(t, tracked)
	st, ok := m.SessionStatus(id)
	if !ok || st.BatchFill != BatchFillV1 {
		t.Fatalf("tracked batch_fill = %q", st.BatchFill)
	}
	res, err := m.Fill(id, multiFieldForm("v"), FillOptions{StopOnError: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != FillOutcomeFilled || strings.Count(ff.got(), "insert") != 2 {
		t.Fatalf("result = %+v steps = %s", res, ff.got())
	}
}

func TestFillFieldFormattingHidesTheValue(t *testing.T) {
	f := FillField{Kind: FillText, Selector: "#a", Value: "SYNTHETIC-FMT-SECRET"}
	for _, s := range []string{f.String(), f.GoString()} {
		if strings.Contains(s, "SECRET") {
			t.Fatal(s)
		}
	}
}
