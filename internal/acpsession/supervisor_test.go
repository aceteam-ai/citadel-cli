//go:build unix

package acpsession

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/acpclient"
	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
)

// ---- recording sink and work source ----

type recSink struct {
	mu     sync.Mutex
	events []Event
	states []LaneState
}

func (r *recSink) Event(e Event) { r.mu.Lock(); r.events = append(r.events, e); r.mu.Unlock() }
func (r *recSink) State(s LaneState) {
	r.mu.Lock()
	r.states = append(r.states, s)
	r.mu.Unlock()
}
func (r *recSink) evs() []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Event(nil), r.events...)
}
func (r *recSink) sts() []LaneState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]LaneState(nil), r.states...)
}
func (r *recSink) kinds() []EventKind {
	var k []EventKind
	for _, e := range r.evs() {
		k = append(k, e.Kind)
	}
	return k
}
func (r *recSink) has(kind EventKind, detail string) bool {
	for _, e := range r.evs() {
		if e.Kind == kind && (detail == "" || e.Detail == detail) {
			return true
		}
	}
	return false
}

// chanWork blocks in Next until a prompt is sent; closing it ends the source.
type chanWork struct {
	ch      chan Prompt
	mu      sync.Mutex
	results []TurnResult
	nexts   int
}

func newChanWork() *chanWork { return &chanWork{ch: make(chan Prompt, 16)} }
func (w *chanWork) Next(ctx context.Context) (Prompt, error) {
	w.mu.Lock()
	w.nexts++
	w.mu.Unlock()
	select {
	case p, ok := <-w.ch:
		if !ok {
			return Prompt{}, errors.New("eof")
		}
		return p, nil
	case <-ctx.Done():
		return Prompt{}, ctx.Err()
	}
}
func (w *chanWork) Done(_ Prompt, r TurnResult) {
	w.mu.Lock()
	w.results = append(w.results, r)
	w.mu.Unlock()
}
func (w *chanWork) res() []TurnResult {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]TurnResult(nil), w.results...)
}

// ---- harness ----

type fixture struct {
	t     *testing.T
	home  string
	cwd   string
	sink  *recSink
	cfg   Config
	sup   *Supervisor
	sleep []time.Duration
	smu   sync.Mutex
}

func seatEntry(t *testing.T) *harnessregistry.Entry {
	t.Helper()
	reg, err := harnessregistry.Default()
	if err != nil {
		t.Fatal(err)
	}
	e, ok := reg.Lookup("agy")
	if !ok {
		t.Fatal("no seat entry")
	}
	return e
}

func newFixture(t *testing.T, sc scenario) *fixture {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, home: t.TempDir(), cwd: t.TempDir(), sink: &recSink{}}
	raw, _ := json.Marshal(sc)
	if err := os.WriteFile(filepath.Join(f.home, "scenario.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	fixed := time.Unix(1_800_000_000, 0)
	f.cfg = Config{
		Entry: seatEntry(t), Binary: bin, Dir: f.cwd,
		Identity:    Identity{User: "tester", Home: f.home, Path: "/usr/bin:/bin"},
		Sink:        f.sink,
		Backoff:     Backoff{Initial: time.Second, Max: 3 * time.Second, StableAfter: time.Hour, MaxConsecutiveFailures: 10},
		InitTimeout: 10 * time.Second, TurnTimeout: 30 * time.Second, StopGrace: 300 * time.Millisecond,
		QuotaCooldown: time.Hour,
		Now:           func() time.Time { return fixed },
		Sleep: func(ctx context.Context, d time.Duration) error {
			f.smu.Lock()
			f.sleep = append(f.sleep, d)
			f.smu.Unlock()
			return ctx.Err()
		},
	}
	return f
}

func (f *fixture) sleeps() []time.Duration {
	f.smu.Lock()
	defer f.smu.Unlock()
	return append([]time.Duration(nil), f.sleep...)
}

// run starts the supervisor and returns its result channel.
func (f *fixture) run(ctx context.Context) <-chan error {
	f.t.Helper()
	s, err := New(f.cfg)
	if err != nil {
		f.t.Fatal(err)
	}
	f.sup = s
	ch := make(chan error, 1)
	ctx, cancel := context.WithCancel(ctx)
	finished := make(chan struct{})
	go func() { ch <- s.Run(ctx); close(finished) }()
	// Whatever the test did, stop the supervisor (which ends the child) when it
	// ends, and wait for it, so no fake harness outlives a failing test.
	f.t.Cleanup(func() {
		cancel()
		select {
		case <-finished:
		case <-time.After(20 * time.Second):
		}
	})
	return ch
}

func (f *fixture) log() []logLine {
	f.t.Helper()
	fh, err := os.Open(filepath.Join(f.home, "log.jsonl"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		f.t.Fatal(err)
	}
	defer fh.Close()
	var out []logLine
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 0, 1<<16), 1<<24)
	for sc.Scan() {
		var l logLine
		if json.Unmarshal(sc.Bytes(), &l) == nil {
			out = append(out, l)
		}
	}
	return out
}

func (f *fixture) logCount(kind, method string) int {
	n := 0
	for _, l := range f.log() {
		if l.Kind == kind && (method == "" || l.Method == method) {
			n++
		}
	}
	return n
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitRun(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return")
		return nil
	}
}

func upd(kind, text string) step { return step{Op: "update", Kind: kind, Text: text} }

func oneTurn(steps ...step) scenario {
	return scenario{Incarnations: []incarnation{{Turns: [][]step{steps}}}}
}

func hasState(states []LaneState, want LaneState) bool {
	for _, s := range states {
		if s == want {
			return true
		}
	}
	return false
}

// ---- construction ----

func TestNewRefusesWhatItMustNot(t *testing.T) {
	f := newFixture(t, oneTurn())
	f.cfg.Work = newChanWork()

	gateway := *f.cfg.Entry
	gateway.Auth = nil // gateway entry: this supervisor renders no gateway bindings
	cases := map[string]func(*Config){
		"non-seat entry": func(c *Config) {
			reg, _ := harnessregistry.Default()
			e, _ := reg.Lookup("claude")
			c.Entry = e
		},
		"nil entry":       func(c *Config) { c.Entry = nil },
		"relative binary": func(c *Config) { c.Binary = "agy" },
		"relative dir":    func(c *Config) { c.Dir = "work" },
		"no work":         func(c *Config) { c.Work = nil },
		"no sink":         func(c *Config) { c.Sink = nil },
		"bad home":        func(c *Config) { c.Identity.Home = "/nonexistent-home-dir" },
		"empty path":      func(c *Config) { c.Identity.Path = "" },
	}
	for name, mut := range cases {
		c := f.cfg
		mut(&c)
		if _, err := New(c); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	c := f.cfg
	c.Entry = &gateway
	if _, err := New(c); err == nil {
		t.Error("an entry that is not seat-authenticated was accepted")
	}
	if _, err := New(f.cfg); err != nil {
		t.Fatalf("control: %v", err)
	}
}

// ---- handshake, argv and environment ----

func TestChildGetsOnlyTheRegistryArgvAndAllowlistedEnv(t *testing.T) {
	t.Setenv("CITADEL_TEST_SECRET", "must-not-leak")
	t.Setenv("ANTHROPIC_API_KEY", "must-not-leak")
	f := newFixture(t, oneTurn(upd("agent_message_chunk", "hi")))
	w := newChanWork()
	f.cfg.Work = w
	ctx, cancel := context.WithCancel(context.Background())
	done := f.run(ctx)
	w.ch <- Prompt{ID: "p1", Text: "hello"}
	eventually(t, "a result", func() bool { return len(w.res()) == 1 })
	cancel()
	waitRun(t, done)

	var start *logLine
	for _, l := range f.log() {
		if l.Kind == "start" {
			l := l
			start = &l
			break
		}
	}
	if start == nil {
		t.Fatal("the harness never started")
	}
	wantArgs, _ := f.cfg.Entry.ACPLaunchArgs()
	if strings.Join(start.Argv, " ") != strings.Join(wantArgs, " ") || len(start.Argv) != 1 {
		t.Fatalf("argv = %v, want exactly the registry row %v", start.Argv, wantArgs)
	}
	got := strings.Join(start.Env, ",")
	if want := "HOME,LANG,LOGNAME,NO_COLOR,PATH,TERM,USER"; got != want {
		t.Fatalf("child env names = %s, want %s", got, want)
	}
	if start.Dir != f.cwd && start.Dir != mustEval(t, f.cwd) {
		t.Fatalf("child dir = %q, want %q", start.Dir, f.cwd)
	}
	if f.logCount("request", "initialize") != 1 || f.logCount("request", "session/new") != 1 {
		t.Fatalf("handshake calls: %+v", f.log())
	}
}

func mustEval(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestEnvAllowlistIsExactlyEnvNames(t *testing.T) {
	id := Identity{User: "u", Home: t.TempDir(), Path: "/usr/bin"}
	var names []string
	for _, kv := range id.Env() {
		names = append(names, strings.SplitN(kv, "=", 2)[0])
	}
	if strings.Join(names, ",") != strings.Join(EnvNames, ",") {
		t.Fatalf("Env() names %v != EnvNames %v", names, EnvNames)
	}
}

// ---- prompt turn with streamed updates ----

func TestPromptTurnMapsStreamedUpdatesToEventsAndStates(t *testing.T) {
	f := newFixture(t, oneTurn(
		upd("agent_thought_chunk", "thinking"),
		step{Op: "update", Kind: "tool_call", Text: "Read file", ToolKind: "read"},
		upd("tool_call_update", ""),
		upd("plan", ""),
		upd("agent_message_chunk", "done"),
		upd("some_future_kind", ""),
		step{Op: "stop", StopReason: "end_turn"},
	))
	w := newChanWork()
	f.cfg.Work = w
	ctx, cancel := context.WithCancel(context.Background())
	done := f.run(ctx)
	w.ch <- Prompt{ID: "p1", Text: "do it"}
	eventually(t, "the turn result", func() bool { return len(w.res()) == 1 })
	cancel()
	if err := waitRun(t, done); err != nil {
		t.Fatal(err)
	}
	if r := w.res()[0]; r.Outcome != TurnCompleted || r.StopReason != "end_turn" {
		t.Fatalf("result = %+v", r)
	}
	var turnKinds []EventKind
	for _, e := range f.sink.evs() {
		switch e.Kind {
		case EventTurnStart, EventThought, EventToolCall, EventToolUpdate, EventPlan, EventMessage, EventOther, EventTurnEnd:
			turnKinds = append(turnKinds, e.Kind)
		}
	}
	want := []EventKind{EventTurnStart, EventThought, EventToolCall, EventToolUpdate, EventPlan, EventMessage, EventOther, EventTurnEnd}
	if len(turnKinds) != len(want) {
		t.Fatalf("event kinds = %v, want %v", turnKinds, want)
	}
	for i := range want {
		if turnKinds[i] != want[i] {
			t.Fatalf("event kinds = %v, want %v", turnKinds, want)
		}
	}
	for _, e := range f.sink.evs() {
		switch e.Kind {
		case EventToolCall:
			if e.ToolKind != "read" || e.ToolCallID != "tc1" || e.Detail != "Read file" {
				t.Errorf("tool_call = %+v", e)
			}
		case EventMessage:
			if e.Text != "done" || e.PromptID != "p1" || e.Turn != 1 {
				t.Errorf("message = %+v", e)
			}
		case EventOther:
			if e.Detail != "some_future_kind" {
				t.Errorf("other = %+v", e)
			}
		}
	}
	st := f.sink.sts()
	if len(st) < 3 || st[0] != (LaneState{Kind: StateIdle}) || st[1] != (LaneState{Kind: StateBusy}) || st[2] != (LaneState{Kind: StateIdle}) {
		t.Fatalf("states = %+v, want idle, busy, idle", st)
	}
}

// ---- idle lane ----

func TestIdleLaneMakesNoHarnessCalls(t *testing.T) {
	f := newFixture(t, oneTurn(upd("agent_message_chunk", "ok")))
	w := newChanWork()
	f.cfg.Work = w
	ctx, cancel := context.WithCancel(context.Background())
	done := f.run(ctx)

	// Before any work: the harness is not even started.
	eventually(t, "Next to block", func() bool { w.mu.Lock(); defer w.mu.Unlock(); return w.nexts == 1 })
	time.Sleep(400 * time.Millisecond)
	if n := len(f.log()); n != 0 {
		t.Fatalf("idle lane touched the harness: %+v", f.log())
	}

	// After a turn the child stays up, and an idle stretch adds no calls.
	w.ch <- Prompt{ID: "p1", Text: "work"}
	eventually(t, "the turn", func() bool { return len(w.res()) == 1 })
	before := len(f.log())
	time.Sleep(500 * time.Millisecond)
	if after := len(f.log()); after != before {
		t.Fatalf("idle lane made %d harness calls", after-before)
	}
	if f.logCount("start", "") != 1 {
		t.Fatal("the child was restarted while idle")
	}
	cancel()
	waitRun(t, done)
}

// ---- permissions ----

func TestPermissionRequestsFollowThePolicy(t *testing.T) {
	steps := []step{
		{Op: "permission", ToolKind: "read"},
		{Op: "permission", ToolKind: "execute"},
		{Op: "permission", ToolKind: "execute", NoReject: true},
		{Op: "permission", ToolKind: ""},
	}
	run := func(p PermissionPolicy) []logLine {
		f := newFixture(t, oneTurn(steps...))
		f.cfg.Policy = p
		w := newChanWork()
		f.cfg.Work = w
		ctx, cancel := context.WithCancel(context.Background())
		done := f.run(ctx)
		w.ch <- Prompt{ID: "p", Text: "x"}
		eventually(t, "the turn", func() bool { return len(w.res()) == 1 })
		cancel()
		waitRun(t, done)
		var out []logLine
		for _, l := range f.log() {
			if l.Method == "session/request_permission" {
				out = append(out, l)
			}
		}
		return out
	}

	policy, err := NewKindPolicy("read")
	if err != nil {
		t.Fatal(err)
	}
	got := run(policy)
	if len(got) != 4 {
		t.Fatalf("answers = %+v", got)
	}
	// read is allowed: allow_once is chosen, never the allow_always listed first.
	if got[0].Outcome != "selected" || got[0].Option != "allow1" {
		t.Errorf("allowed read answered %+v", got[0])
	}
	// execute is refused with the reject option offered.
	if got[1].Outcome != "selected" || got[1].Option != "reject1" {
		t.Errorf("refused execute answered %+v", got[1])
	}
	// refused with no reject option offered: cancelled, never an allow.
	if got[2].Outcome != "cancelled" || got[2].Option != "" {
		t.Errorf("refused execute with no reject option answered %+v", got[2])
	}
	// an unknown (empty) kind is refused even by a policy that names kinds.
	if got[3].Option != "reject1" {
		t.Errorf("empty kind answered %+v", got[3])
	}

	// The default policy refuses everything, including a read.
	for i, g := range run(nil) {
		if g.Option == "allow1" || g.Option == "always1" {
			t.Errorf("default policy allowed request %d: %+v", i, g)
		}
	}
}

func TestKindPolicyRefusesUnknownKindNames(t *testing.T) {
	if _, err := NewKindPolicy("read", "format_disk"); err == nil {
		t.Fatal("an unknown tool kind was accepted")
	}
}

func TestPermissionEventsReportTheDecision(t *testing.T) {
	f := newFixture(t, oneTurn(step{Op: "permission", ToolKind: "read"}, step{Op: "permission", ToolKind: "execute"}))
	p, _ := NewKindPolicy("read")
	f.cfg.Policy = p
	w := newChanWork()
	f.cfg.Work = w
	ctx, cancel := context.WithCancel(context.Background())
	done := f.run(ctx)
	w.ch <- Prompt{ID: "p", Text: "x"}
	eventually(t, "the turn", func() bool { return len(w.res()) == 1 })
	cancel()
	waitRun(t, done)
	var got []string
	for _, e := range f.sink.evs() {
		if e.Kind == EventPermission {
			got = append(got, e.ToolKind+":"+e.Detail)
		}
	}
	if strings.Join(got, ",") != "read:allowed,execute:refused" {
		t.Fatalf("permission events = %v", got)
	}
}

// ---- quota ----

func quotaClassifier(f Failure) string {
	if f.Err != nil && strings.Contains(string(f.Err.Data), "usage_exhausted") {
		return BlockedQuota
	}
	return ""
}

func quotaScenario() scenario {
	return oneTurn(step{Op: "error", Code: -32000, Message: "limit reached", Data: json.RawMessage(`{"reason":"usage_exhausted"}`)})
}

func TestQuotaFailureBlocksTheLaneWhenClassified(t *testing.T) {
	f := newFixture(t, quotaScenario())
	f.cfg.Classify = quotaClassifier
	w := newChanWork()
	f.cfg.Work = w
	ctx, cancel := context.WithCancel(context.Background())
	done := f.run(ctx)
	w.ch <- Prompt{ID: "p", Text: "x"}
	eventually(t, "the turn", func() bool { return len(w.res()) == 1 })
	eventually(t, "the cooldown sleep", func() bool { return len(f.sleeps()) == 1 })
	if r := w.res()[0]; r.Outcome != TurnBlocked || r.Reason != BlockedQuota {
		t.Fatalf("result = %+v", r)
	}
	if !hasState(f.sink.sts(), LaneState{Kind: StateBlocked, Reason: BlockedQuota}) {
		t.Fatalf("states = %+v", f.sink.sts())
	}
	if d := f.sleeps()[0]; d != f.cfg.QuotaCooldown {
		t.Fatalf("cooldown = %v", d)
	}
	cancel()
	waitRun(t, done)
}

// With no classifier the same failure is an ordinary failed turn: no signal is
// guessed from the harness's text.
func TestQuotaIsNotGuessedWithoutAClassifier(t *testing.T) {
	f := newFixture(t, quotaScenario())
	w := newChanWork()
	f.cfg.Work = w
	ctx, cancel := context.WithCancel(context.Background())
	done := f.run(ctx)
	w.ch <- Prompt{ID: "p", Text: "x"}
	eventually(t, "the turn", func() bool { return len(w.res()) == 1 })
	cancel()
	waitRun(t, done)
	if r := w.res()[0]; r.Outcome != TurnFailed {
		t.Fatalf("result = %+v", r)
	}
	for _, s := range f.sink.sts() {
		if s.Kind == StateBlocked {
			t.Fatalf("lane blocked without a classifier: %+v", f.sink.sts())
		}
	}
}

func TestAuthRequiredAtSessionSetupBlocksAndStops(t *testing.T) {
	sc := scenario{Incarnations: []incarnation{{SessionNewError: -32000}}}
	f := newFixture(t, sc)
	f.cfg.Classify = func(f Failure) string {
		if f.Stage == "session_new" && f.Err != nil && f.Err.Code == -32000 {
			return BlockedAuth
		}
		return ""
	}
	w := newChanWork()
	f.cfg.Work = w
	w.ch <- Prompt{ID: "p", Text: "x"}
	err := waitRun(t, f.run(context.Background()))
	if !errors.Is(err, ErrBlockedAuth) {
		t.Fatalf("Run = %v", err)
	}
	if !hasState(f.sink.sts(), LaneState{Kind: StateBlocked, Reason: BlockedAuth}) {
		t.Fatalf("states = %+v", f.sink.sts())
	}
	if r := w.res(); len(r) != 1 || r[0].Reason != BlockedAuth {
		t.Fatalf("results = %+v", r)
	}
}

// ---- crash, restart and backoff ----

func TestCrashMidTurnIsNotResentAndRestartsWithBackoff(t *testing.T) {
	sc := scenario{Incarnations: []incarnation{
		{Turns: [][]step{{upd("agent_message_chunk", "partial"), {Op: "crash"}}}},
		{Turns: [][]step{{upd("agent_message_chunk", "second")}}},
	}}
	f := newFixture(t, sc)
	w := newChanWork()
	f.cfg.Work = w
	ctx, cancel := context.WithCancel(context.Background())
	done := f.run(ctx)
	w.ch <- Prompt{ID: "p1", Text: "first prompt"}
	eventually(t, "the crashed turn", func() bool { return len(w.res()) == 1 })
	if r := w.res()[0]; r.Outcome != TurnChildCrashed {
		t.Fatalf("result = %+v", r)
	}
	if !f.sink.has(EventChildExit, "exit=3") {
		t.Fatalf("no child_exited exit=3 event: %+v", f.sink.evs())
	}
	w.ch <- Prompt{ID: "p2", Text: "second prompt"}
	eventually(t, "the second turn", func() bool { return len(w.res()) == 2 })
	cancel()
	waitRun(t, done)
	if r := w.res()[1]; r.Outcome != TurnCompleted {
		t.Fatalf("result = %+v", r)
	}
	if f.logCount("start", "") != 2 {
		t.Fatalf("starts = %d, want 2", f.logCount("start", ""))
	}
	// At most once: the crashed prompt was never sent to the new child.
	count := map[string]int{}
	for _, l := range f.log() {
		if l.Method == "session/prompt" {
			count[l.Text]++
		}
	}
	if count["first prompt"] != 1 || count["second prompt"] != 1 {
		t.Fatalf("prompt deliveries = %v", count)
	}
	if got := f.sleeps(); len(got) != 1 || got[0] != time.Second {
		t.Fatalf("backoff delays = %v, want [1s]", got)
	}
}

func TestBackoffDoublesIsCappedAndResetsAfterAGoodTurn(t *testing.T) {
	crashAtStart := incarnation{ExitBeforeInit: true}
	sc := scenario{Incarnations: []incarnation{
		crashAtStart, crashAtStart, crashAtStart, crashAtStart, // 4 failures: 1s 2s 3s(cap) 3s(cap)
		{Turns: [][]step{{upd("agent_message_chunk", "ok")}, {{Op: "crash"}}}}, // good turn, then crash
		{Turns: [][]step{{upd("agent_message_chunk", "ok")}}},
	}}
	f := newFixture(t, sc)
	w := newChanWork()
	f.cfg.Work = w
	ctx, cancel := context.WithCancel(context.Background())
	done := f.run(ctx)
	w.ch <- Prompt{ID: "p1", Text: "a"}
	eventually(t, "first result", func() bool { return len(w.res()) == 1 })
	want := []time.Duration{time.Second, 2 * time.Second, 3 * time.Second, 3 * time.Second}
	if got := f.sleeps(); !equalDurations(got, want) {
		t.Fatalf("delays = %v, want %v", got, want)
	}
	if r := w.res()[0]; r.Outcome != TurnCompleted {
		t.Fatalf("result = %+v", r)
	}
	// The good turn reset the count: the next crash waits the initial delay.
	w.ch <- Prompt{ID: "p2", Text: "b"} // crashes the child
	eventually(t, "crash result", func() bool { return len(w.res()) == 2 })
	w.ch <- Prompt{ID: "p3", Text: "c"}
	eventually(t, "third result", func() bool { return len(w.res()) == 3 })
	want = append(want, time.Second)
	if got := f.sleeps(); !equalDurations(got, want) {
		t.Fatalf("delays after the reset = %v, want %v", got, want)
	}
	cancel()
	waitRun(t, done)
}

func equalDurations(a, b []time.Duration) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestCrashLoopGivesUp(t *testing.T) {
	f := newFixture(t, scenario{Incarnations: []incarnation{{ExitBeforeInit: true}}})
	f.cfg.Backoff.MaxConsecutiveFailures = 3
	w := newChanWork()
	f.cfg.Work = w
	w.ch <- Prompt{ID: "p", Text: "x"}
	err := waitRun(t, f.run(context.Background()))
	if !errors.Is(err, ErrCrashLoop) {
		t.Fatalf("Run = %v", err)
	}
	if f.logCount("start", "") != 3 {
		t.Fatalf("starts = %d, want 3", f.logCount("start", ""))
	}
	if !hasState(f.sink.sts(), LaneState{Kind: StateBlocked, Reason: BlockedCrashLoop}) {
		t.Fatalf("states = %+v", f.sink.sts())
	}
	if r := w.res(); len(r) != 1 || r[0].Outcome != TurnBlocked {
		t.Fatalf("results = %+v", r)
	}
}

func TestProtocolVersionMismatchIsAFailedStartNotASession(t *testing.T) {
	f := newFixture(t, scenario{Incarnations: []incarnation{{ProtocolVersion: 2}, {}}})
	w := newChanWork()
	f.cfg.Work = w
	ctx, cancel := context.WithCancel(context.Background())
	done := f.run(ctx)
	w.ch <- Prompt{ID: "p", Text: "x"}
	eventually(t, "the turn", func() bool { return len(w.res()) == 1 })
	cancel()
	waitRun(t, done)
	if f.logCount("start", "") != 2 || f.logCount("request", "session/new") != 1 {
		t.Fatalf("log = %+v", f.log())
	}
	if !equalDurations(f.sleeps(), []time.Duration{time.Second}) {
		t.Fatalf("delays = %v", f.sleeps())
	}
}

// ---- hostile messages ----

func TestOversizedUnknownAndMalformedMessagesAreRefusedWithoutCrashing(t *testing.T) {
	f := newFixture(t, oneTurn(
		step{Op: "raw", Line: `{"jsonrpc":"2.0","method":"session/update","params":{"pad":"`, Pad: 2 << 20},
		step{Op: "raw", Line: `this is not json`},
		step{Op: "raw", Line: `{"jsonrpc":"2.0","method":"vendor/extension","params":{}}`},
		step{Op: "raw", Line: `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-1","update":{}}}`},
		step{Op: "raw", Line: `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"other","update":{"sessionUpdate":"plan"}}}`},
		step{Op: "unknown_request"},
		upd("agent_message_chunk", "still alive"),
	))
	w := newChanWork()
	f.cfg.Work = w
	ctx, cancel := context.WithCancel(context.Background())
	done := f.run(ctx)
	w.ch <- Prompt{ID: "p", Text: "x"}
	eventually(t, "the turn", func() bool { return len(w.res()) == 1 })
	cancel()
	waitRun(t, done)

	if r := w.res()[0]; r.Outcome != TurnCompleted {
		t.Fatalf("result = %+v", r)
	}
	for _, d := range []string{"oversized", "malformed", "session_mismatch", "unknown_method"} {
		if !f.sink.has(EventRefused, d) {
			t.Errorf("no refused event %q in %v", d, f.sink.evs())
		}
	}
	if !f.sink.has(EventOther, "vendor/extension") {
		t.Errorf("unknown notification not reported as other: %+v", f.sink.evs())
	}
	var msg bool
	for _, e := range f.sink.evs() {
		if e.Kind == EventMessage && e.Text == "still alive" {
			msg = true
		}
	}
	if !msg {
		t.Error("the message after the hostile ones was lost")
	}
	// The unknown agent request was answered, not left hanging.
	var answered bool
	for _, l := range f.log() {
		if l.Kind == "response" && l.Method == "fs/read_text_file" && l.ErrCode == acpclient.CodeMethodNotFound {
			answered = true
		}
	}
	if !answered {
		t.Error("the unknown request was not answered with method-not-found")
	}
	if f.logCount("start", "") != 1 {
		t.Error("hostile input restarted the child")
	}
}

func TestEventsPerTurnAreBounded(t *testing.T) {
	var steps []step
	for i := 0; i < 20; i++ {
		steps = append(steps, upd("agent_message_chunk", "x"))
	}
	f := newFixture(t, oneTurn(steps...))
	f.cfg.MaxEventsPerTurn = 5
	w := newChanWork()
	f.cfg.Work = w
	ctx, cancel := context.WithCancel(context.Background())
	done := f.run(ctx)
	w.ch <- Prompt{ID: "p", Text: "x"}
	eventually(t, "the turn", func() bool { return len(w.res()) == 1 })
	cancel()
	waitRun(t, done)
	msgs, trunc := 0, 0
	for _, e := range f.sink.evs() {
		switch e.Kind {
		case EventMessage:
			msgs++
		case EventTruncated:
			trunc++
		}
	}
	if msgs != 5 || trunc != 1 {
		t.Fatalf("messages %d truncations %d", msgs, trunc)
	}
}

func TestInvalidPromptIsRefusedBeforeTheHarnessIsTouched(t *testing.T) {
	f := newFixture(t, oneTurn())
	w := newChanWork()
	f.cfg.Work = w
	ctx, cancel := context.WithCancel(context.Background())
	done := f.run(ctx)
	w.ch <- Prompt{ID: "p", Text: ""}
	w.ch <- Prompt{ID: "q", Text: "bad\x00nul"}
	w.ch <- Prompt{ID: "r", Text: strings.Repeat("a", MaxPromptBytes+1)}
	eventually(t, "three results", func() bool { return len(w.res()) == 3 })
	cancel()
	waitRun(t, done)
	for _, r := range w.res() {
		if r.Outcome != TurnInvalid {
			t.Fatalf("result = %+v", r)
		}
	}
	if len(f.log()) != 0 {
		t.Fatal("an invalid prompt started the harness")
	}
}

// ---- stop ----

func pidGone(pid int) bool {
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

func childPid(t *testing.T, f *fixture) int {
	t.Helper()
	for _, l := range f.log() {
		if l.Kind == "start" {
			return l.Pid
		}
	}
	t.Fatal("no child pid")
	return 0
}

// stopScenario runs a turn that waits (or hangs), stops the supervisor in the
// middle of it and returns how long the stop took and the fixture.
func stopScenario(t *testing.T, sc scenario) (*fixture, *chanWork, time.Duration, error) {
	t.Helper()
	f := newFixture(t, sc)
	w := newChanWork()
	f.cfg.Work = w
	ctx, cancel := context.WithCancel(context.Background())
	done := f.run(ctx)
	w.ch <- Prompt{ID: "p", Text: "long task"}
	eventually(t, "the prompt to reach the harness", func() bool { return f.logCount("request", "session/prompt") == 1 })
	start := time.Now()
	cancel()
	err := waitRun(t, done)
	return f, w, time.Since(start), err
}

// A harness that honors session/cancel ends the turn itself; the supervisor
// then terminates the process.
func TestStopCancelsTheTurnThenTerminates(t *testing.T) {
	f, w, took, err := stopScenario(t, oneTurn(step{Op: "wait_cancel"}))
	if err != nil {
		t.Fatal(err)
	}
	if f.logCount("notification", "session/cancel") != 1 {
		t.Fatal("session/cancel was not sent")
	}
	if r := w.res(); len(r) != 1 || r[0].Outcome != TurnCancelled || r[0].StopReason != "cancelled" {
		t.Fatalf("results = %+v", r)
	}
	if !pidGone(childPid(t, f)) {
		t.Fatal("the harness survived the stop")
	}
	if took > 5*time.Second {
		t.Fatalf("a cooperative stop took %v", took)
	}
}

// A harness that ignores the cancel is given the grace period, then terminated.
func TestStopTerminatesAHarnessThatIgnoresCancel(t *testing.T) {
	f, w, took, err := stopScenario(t, oneTurn(step{Op: "hang"}))
	if err != nil {
		t.Fatal(err)
	}
	if took < f.cfg.StopGrace {
		t.Fatalf("stopped in %v, before the %v grace", took, f.cfg.StopGrace)
	}
	if r := w.res(); len(r) != 1 || r[0].Outcome != TurnCancelled {
		t.Fatalf("results = %+v", r)
	}
	if !pidGone(childPid(t, f)) {
		t.Fatal("the harness survived the stop")
	}
}

// A harness that also ignores SIGTERM is killed after the grace period.
func TestStopKillsAHarnessThatIgnoresTerminate(t *testing.T) {
	sc := scenario{Incarnations: []incarnation{{IgnoreTerm: true, Turns: [][]step{{{Op: "hang"}}}}}}
	f, _, took, err := stopScenario(t, sc)
	if err != nil {
		t.Fatal(err)
	}
	if took < 2*f.cfg.StopGrace {
		t.Fatalf("stopped in %v: cancel grace and terminate grace should both have elapsed", took)
	}
	if took > 4*time.Second {
		t.Fatalf("the kill was not sent when the terminate grace ended (%v)", took)
	}
	if !pidGone(childPid(t, f)) {
		t.Fatal("the harness survived the kill")
	}
}

func TestStopWhileIdleTerminatesTheChild(t *testing.T) {
	f := newFixture(t, oneTurn(upd("agent_message_chunk", "x")))
	w := newChanWork()
	f.cfg.Work = w
	ctx, cancel := context.WithCancel(context.Background())
	done := f.run(ctx)
	w.ch <- Prompt{ID: "p", Text: "x"}
	eventually(t, "the turn", func() bool { return len(w.res()) == 1 })
	cancel()
	if err := waitRun(t, done); err != nil {
		t.Fatal(err)
	}
	if !pidGone(childPid(t, f)) {
		t.Fatal("the idle harness survived the stop")
	}
	if f.logCount("notification", "session/cancel") != 0 {
		t.Fatal("a cancel was sent with no turn in flight")
	}
}

// A child that stops reading its stdin leaves the prompt write blocked (the
// prompt is bigger than a pipe buffer). A stop and a turn timeout must still
// finish: the cancel cannot wait on that write.
func TestStopAndTimeoutDoNotWaitOnAChildThatStoppedReading(t *testing.T) {
	big := Prompt{ID: "p", Text: strings.Repeat("a", MaxPromptBytes)}
	deaf := scenario{Incarnations: []incarnation{{DeafAfterSession: true}, {Turns: [][]step{{upd("agent_message_chunk", "ok")}}}}}

	// Stop.
	f := newFixture(t, deaf)
	w := newChanWork()
	f.cfg.Work = w
	ctx, cancel := context.WithCancel(context.Background())
	done := f.run(ctx)
	w.ch <- big
	eventually(t, "the session to open", func() bool { return f.sink.has(EventTurnStart, "") })
	time.Sleep(100 * time.Millisecond) // the prompt write is now blocked
	start := time.Now()
	cancel()
	if err := waitRun(t, done); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 8*time.Second {
		t.Fatalf("stop took %v", took)
	}
	if !pidGone(childPid(t, f)) {
		t.Fatal("the deaf harness survived the stop")
	}

	// Turn timeout: the same child is replaced and the next prompt is served.
	f = newFixture(t, deaf)
	f.cfg.TurnTimeout = 300 * time.Millisecond
	w = newChanWork()
	f.cfg.Work = w
	ctx, cancel = context.WithCancel(context.Background())
	done = f.run(ctx)
	w.ch <- big
	eventually(t, "timeout result", func() bool { return len(w.res()) == 1 })
	if r := w.res()[0]; r.Outcome != TurnFailed {
		t.Fatalf("result = %+v", r)
	}
	w.ch <- Prompt{ID: "q", Text: "small"}
	eventually(t, "second result", func() bool { return len(w.res()) == 2 })
	cancel()
	waitRun(t, done)
	if r := w.res()[1]; r.Outcome != TurnCompleted {
		t.Fatalf("result = %+v", r)
	}
}

// Once the leader is reaped the group is swept and never signalled again.
func TestLeaderExitSweepsItsProcessGroup(t *testing.T) {
	st, err := NewStarter()
	if err != nil {
		t.Skip(err)
	}
	// sh starts a background sleeper in its group and exits at once.
	p, err := st.Start(Spec{Path: "/bin/sh", Args: []string{"-c", "sleep 300 & echo $! ; exit 0"}, Env: []string{"PATH=/usr/bin:/bin"}, Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(p.Stdout()).ReadString('\n')
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatalf("sleeper pid %q: %v", line, err)
	}
	<-p.Done()
	if !pidGone(pid) {
		t.Fatal("a descendant outlived its leader")
	}
	if err := p.Kill(); err != nil || p.Terminate() != nil {
		t.Fatal("signalling a reaped child must be a no-op")
	}
}

func TestTurnTimeoutCancelsAndReplacesTheChild(t *testing.T) {
	sc := scenario{Incarnations: []incarnation{
		{Turns: [][]step{{{Op: "hang"}}}},
		{Turns: [][]step{{upd("agent_message_chunk", "fine")}}},
	}}
	f := newFixture(t, sc)
	f.cfg.TurnTimeout = 200 * time.Millisecond
	w := newChanWork()
	f.cfg.Work = w
	ctx, cancel := context.WithCancel(context.Background())
	done := f.run(ctx)
	w.ch <- Prompt{ID: "p1", Text: "slow"}
	eventually(t, "timeout result", func() bool { return len(w.res()) == 1 })
	if r := w.res()[0]; r.Outcome != TurnFailed || !f.sink.has(EventError, "turn_timeout") {
		t.Fatalf("result %+v events %+v", r, f.sink.evs())
	}
	w.ch <- Prompt{ID: "p2", Text: "next"}
	eventually(t, "second result", func() bool { return len(w.res()) == 2 })
	cancel()
	waitRun(t, done)
	if r := w.res()[1]; r.Outcome != TurnCompleted || f.logCount("start", "") != 2 {
		t.Fatalf("result %+v starts %d", r, f.logCount("start", ""))
	}
}

// ---- static work and wiring guards ----

func TestStaticWorkEndsTheRunCleanlyWhenDrained(t *testing.T) {
	f := newFixture(t, oneTurn(upd("agent_message_chunk", "x")))
	w := NewStaticWork(Prompt{ID: "only", Text: "just one"})
	f.cfg.Work = w
	if err := waitRun(t, f.run(context.Background())); err != nil {
		t.Fatal(err)
	}
	if r := w.Results(); len(r) != 1 || r[0].Outcome != TurnCompleted {
		t.Fatalf("results = %+v", r)
	}
	if !pidGone(childPid(t, f)) {
		t.Fatal("the harness outlived Run")
	}
}

// ---- wedged setup, hostile floods, bounds ----

func firstPid(f *fixture) int {
	for _, l := range f.log() {
		if l.Kind == "start" {
			return l.Pid
		}
	}
	return 0
}

// A child that floods requests and then stops reading cannot hold session setup
// past InitTimeout, and a stop is not blocked by it either; the child is killed
// even though it ignores SIGTERM.
func TestSetupCannotBeWedgedByAChildThatFloodsAndStopsReading(t *testing.T) {
	for _, flood := range []string{"big_id", "small"} {
		t.Run(flood, func(t *testing.T) {
			f := newFixture(t, scenario{Incarnations: []incarnation{{StartupFlood: flood, IgnoreTerm: true}}})
			f.cfg.InitTimeout = 500 * time.Millisecond
			f.cfg.Backoff.MaxConsecutiveFailures = 1
			w := newChanWork()
			f.cfg.Work = w
			w.ch <- Prompt{ID: "p", Text: "x"}
			start := time.Now()
			err := waitRun(t, f.run(context.Background()))
			took := time.Since(start)
			if !errors.Is(err, ErrCrashLoop) {
				t.Fatalf("Run = %v", err)
			}
			if limit := f.cfg.InitTimeout + 3*f.cfg.StopGrace + 3*time.Second; took > limit {
				t.Fatalf("setup took %v, limit %v", took, limit)
			}
			if !pidGone(firstPid(f)) {
				t.Fatal("the flooding child survived")
			}
		})
	}
}

func TestStopDuringWedgedSetupDoesNotWait(t *testing.T) {
	f := newFixture(t, scenario{Incarnations: []incarnation{{StartupFlood: "small", IgnoreTerm: true}}})
	w := newChanWork()
	f.cfg.Work = w
	w.ch <- Prompt{ID: "p", Text: "x"}
	ctx, cancel := context.WithCancel(context.Background())
	done := f.run(ctx)
	eventually(t, "the child to start", func() bool { return f.logCount("start", "") == 1 })
	time.Sleep(300 * time.Millisecond)
	start := time.Now()
	cancel()
	if err := waitRun(t, done); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 3*f.cfg.StopGrace+3*time.Second {
		t.Fatalf("stop took %v", took)
	}
	if !pidGone(firstPid(f)) {
		t.Fatal("the child survived the stop")
	}
}

func childDriven(evs []Event) int {
	n := 0
	for _, e := range evs {
		switch e.Kind {
		case EventOther, EventRefused, EventPermission, EventMessage, EventToolCall, EventToolUpdate, EventPlan, EventThought:
			n++
		}
	}
	return n
}

// repliesLogged counts the replies the fake harness has received to the
// requests it sent. The supervisor answers a permission request only after it
// has counted and reported it, so n replies mean n requests are fully handled.
func repliesLogged(f *fixture) int {
	n := 0
	for _, l := range f.log() {
		if l.Kind == "other" && l.Method == "" {
			n++
		}
	}
	return n
}

// Every harness-driven event is bounded, not just session/update: unknown
// notifications, refusals, foreign-session updates and permission requests, in
// a turn and while idle.
//
// The two floods are kept apart deterministically. The harness answers the prompt
// only after the client has answered every request of the turn flood, so nothing
// of the turn is still being handled when the turn ends; the idle flood is then
// held back until the turn is closed (Work.Done runs after it). The test counts
// only after the client has answered every request of the idle flood.
func TestEveryHarnessDrivenEventIsBoundedInATurnAndWhileIdle(t *testing.T) {
	const flood = 100 // of each of the four kinds, each in the turn and while idle
	sc := scenario{Incarnations: []incarnation{{IdleFlood: flood, IdleFloodGate: true, Turns: [][]step{{{Op: "flood", Code: flood, WaitReplies: true}}}}}}
	f := newFixture(t, sc)
	f.cfg.MaxEventsPerTurn = 10
	f.cfg.MaxIdleEvents = 10
	w := newChanWork()
	f.cfg.Work = w
	ctx, cancel := context.WithCancel(context.Background())
	done := f.run(ctx)
	w.ch <- Prompt{ID: "p", Text: "x"}
	eventually(t, "the turn", func() bool { return len(w.res()) == 1 })
	if err := os.WriteFile(filepath.Join(f.home, "idle-go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the idle flood to be sent", func() bool { return f.logCount("flood_done", "") == 1 })
	eventually(t, "the idle flood's requests to be answered", func() bool { return repliesLogged(f) >= 2*flood })
	cancel()
	waitRun(t, done)

	evs := f.sink.evs()
	var inTurn, afterTurn []Event
	var in bool
	for _, e := range evs {
		switch e.Kind {
		case EventTurnStart:
			in = true
			continue
		case EventTurnEnd:
			in = false
			continue
		}
		if in {
			inTurn = append(inTurn, e)
		} else {
			afterTurn = append(afterTurn, e)
		}
	}
	// Each flood is four times the bound, so the bound is what held it: exactly
	// 10 events got through in each phase, and one summary says the rest were
	// dropped.
	if n := childDriven(inTurn); n != 10 {
		t.Errorf("%d harness-driven events in one turn, want exactly the bound 10", n)
	}
	if n := childDriven(afterTurn); n != 10 {
		t.Errorf("%d harness-driven events while idle, want exactly the bound 10", n)
	}
	count := func(es []Event, k EventKind) int {
		n := 0
		for _, e := range es {
			if e.Kind == k {
				n++
			}
		}
		return n
	}
	if n := count(inTurn, EventTruncated); n != 1 {
		t.Errorf("truncation summaries in the turn = %d, want 1", n)
	}
	if n := count(afterTurn, EventTruncated); n != 1 {
		t.Errorf("truncation summaries in the idle window = %d, want 1", n)
	}
	// Both floods were large: the bound is what held them.
	if f.logCount("flood_done", "") != 1 {
		t.Error("idle flood did not run")
	}
}

// A permission request for a session other than the open one is answered
// cancelled, whatever the policy says.
func TestPermissionRequestForAnotherSessionIsCancelled(t *testing.T) {
	f := newFixture(t, oneTurn(step{Op: "permission", ToolKind: "read", Session: "someone-else"}, step{Op: "permission", ToolKind: "read"}))
	p, _ := NewKindPolicy("read")
	f.cfg.Policy = p
	w := newChanWork()
	f.cfg.Work = w
	ctx, cancel := context.WithCancel(context.Background())
	done := f.run(ctx)
	w.ch <- Prompt{ID: "p", Text: "x"}
	eventually(t, "the turn", func() bool { return len(w.res()) == 1 })
	cancel()
	waitRun(t, done)
	var got []logLine
	for _, l := range f.log() {
		if l.Method == "session/request_permission" {
			got = append(got, l)
		}
	}
	if len(got) != 2 || got[0].Outcome != "cancelled" || got[0].Option != "" {
		t.Fatalf("foreign-session request answered %+v", got)
	}
	if got[1].Option != "allow1" {
		t.Fatalf("control: own-session request answered %+v", got[1])
	}
}

// The client advertises no capability the supervisor does not serve.
func TestInitializeAdvertisesNoFileOrTerminalCapability(t *testing.T) {
	f := newFixture(t, oneTurn())
	w := newChanWork()
	f.cfg.Work = w
	ctx, cancel := context.WithCancel(context.Background())
	done := f.run(ctx)
	w.ch <- Prompt{ID: "p", Text: "x"}
	eventually(t, "the turn", func() bool { return len(w.res()) == 1 })
	cancel()
	waitRun(t, done)
	for _, l := range f.log() {
		if l.Method == "initialize" {
			var caps struct {
				FS       map[string]bool `json:"fs"`
				Terminal bool            `json:"terminal"`
			}
			if err := json.Unmarshal([]byte(l.Caps), &caps); err != nil {
				t.Fatalf("caps %q: %v", l.Caps, err)
			}
			if caps.Terminal || caps.FS["readTextFile"] || caps.FS["writeTextFile"] {
				t.Fatalf("capabilities advertised: %s", l.Caps)
			}
			return
		}
	}
	t.Fatal("no initialize call")
}

func TestChildProvidedStringsInEventsAreBounded(t *testing.T) {
	f := newFixture(t, oneTurn(step{Op: "stop", StopReason: strings.Repeat("é", 5000)}))
	w := newChanWork()
	f.cfg.Work = w
	ctx, cancel := context.WithCancel(context.Background())
	done := f.run(ctx)
	w.ch <- Prompt{ID: "p", Text: "x"}
	eventually(t, "the turn", func() bool { return len(w.res()) == 1 })
	cancel()
	waitRun(t, done)
	if got := w.res()[0].StopReason; len(got) > 64 || got == "" {
		t.Fatalf("result stop reason is %d bytes", len(got))
	}
	for _, e := range f.sink.evs() {
		if e.Kind == EventTurnEnd && len(e.StopReason) > 64 {
			t.Fatalf("event stop reason is %d bytes", len(e.StopReason))
		}
	}
}

func TestNewRefusesAnUnsafeWorkingDirectory(t *testing.T) {
	f := newFixture(t, oneTurn())
	f.cfg.Work = newChanWork()
	open := t.TempDir()
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, dir := range map[string]string{"world-writable": open, "missing": "/nonexistent-cwd-dir", "file": file} {
		c := f.cfg
		c.Dir = dir
		if _, err := New(c); err == nil {
			t.Errorf("%s working directory was accepted", name)
		}
	}
	if os.Geteuid() != 0 {
		c := f.cfg
		c.Dir = "/"
		if _, err := New(c); err == nil {
			t.Error("a working directory owned by another user was accepted")
		}
	}
}

func TestCurrentIdentityRefusesRoot(t *testing.T) {
	old := geteuid
	geteuid = func() int { return 0 }
	t.Cleanup(func() { geteuid = old })
	if _, err := CurrentIdentity("", "/usr/bin"); err == nil || !strings.Contains(err.Error(), "root") {
		t.Fatalf("err = %v", err)
	}
	geteuid = old
	if os.Geteuid() != 0 {
		if _, err := CurrentIdentity("", "/usr/bin"); err != nil {
			t.Fatalf("control: %v", err)
		}
	}
}

// The idle bound is per window: it resets when the window has passed.
func TestIdleEventWindowRollsOver(t *testing.T) {
	f := newFixture(t, oneTurn())
	f.cfg.Work = newChanWork()
	f.cfg.MaxIdleEvents = 3
	f.cfg.IdleWindow = time.Minute
	now := time.Unix(1_800_000_000, 0)
	f.cfg.Now = func() time.Time { return now }
	s, err := New(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		s.childEvent(Event{Kind: EventOther})
	}
	if got := f.sink.kinds(); len(got) != 4 || got[3] != EventTruncated {
		t.Fatalf("first window: %v", got)
	}
	now = now.Add(2 * time.Minute)
	s.childEvent(Event{Kind: EventOther})
	s.childEvent(Event{Kind: EventOther})
	if got := f.sink.kinds(); len(got) != 6 {
		t.Fatalf("after the window rolled over: %v", got)
	}
}
