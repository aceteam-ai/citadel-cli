//go:build unix

package acpsession

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

// A write that had to be abandoned while the lane was idle closes the child's
// stdin. The child is then unusable: the next prompt must start a replacement
// (counted as a failure, so with backoff), not fail instantly on the dead pipe.
func TestAnIdleAbortedChildIsReplacedBeforeTheNextTurn(t *testing.T) {
	f := newFixture(t, scenario{Incarnations: []incarnation{
		{IdleDeafFlood: true, IgnoreTerm: true, Turns: [][]step{{upd("agent_message_chunk", "one")}}},
		{Turns: [][]step{{upd("agent_message_chunk", "two")}}},
	}})
	f.cfg.ReplyTimeout = 300 * time.Millisecond
	f.cfg.NotifyTimeout = 300 * time.Millisecond
	w := newChanWork()
	f.cfg.Work = w
	done := f.run(context.Background())
	w.ch <- Prompt{ID: "p1", Text: "a"}
	eventually(t, "the first turn", func() bool { return len(w.res()) == 1 })
	first := firstPid(f)
	eventually(t, "the deaf child's stuck replies to abort its stdin", func() bool {
		f.sup.mu.Lock()
		c := f.sup.child
		f.sup.mu.Unlock()
		return c != nil && c.isUnusable()
	})
	w.ch <- Prompt{ID: "p2", Text: "b"}
	eventually(t, "the second turn", func() bool { return len(w.res()) == 2 })
	for i, r := range w.res() {
		if r.Outcome != TurnCompleted {
			t.Fatalf("turn %d = %+v, want completed", i+1, r)
		}
	}
	if n := f.logCount("start", ""); n != 2 {
		t.Fatalf("the harness was started %d times, want a replacement (2)", n)
	}
	if !f.sink.has(EventChildExit, "unusable") {
		t.Fatalf("the replacement was not reported: %v", f.sink.kinds())
	}
	var backoff bool
	for _, d := range f.sleeps() {
		backoff = backoff || d > 0
	}
	if !backoff {
		t.Fatal("the replacement was not counted as a failure (no backoff)")
	}
	if !pidGone(first) {
		t.Fatal("the unusable child survived its replacement")
	}
	_ = done
}

// The flood arrives after initialize was written, while session/new is still
// to be sent: setup is still bounded by InitTimeout and the child is killed.
func TestSetupCannotBeWedgedByAFloodAfterInitialize(t *testing.T) {
	f := newFixture(t, scenario{Incarnations: []incarnation{{FloodAfterInit: true, IgnoreTerm: true}}})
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
	if !f.sink.has(EventError, "harness session_new failed") {
		t.Fatalf("setup should have failed at session/new: %v", f.sink.evs())
	}
}

// session/new answers with a session id; one over 128 bytes is not accepted,
// exactly 128 is.
func TestSessionIDLengthCap(t *testing.T) {
	run := func(n int, failures int) (*fixture, *chanWork, error) {
		f := newFixture(t, scenario{Incarnations: []incarnation{{LongSession: n, Turns: [][]step{{upd("agent_message_chunk", "hi")}}}}})
		f.cfg.Backoff.MaxConsecutiveFailures = failures
		w := newChanWork()
		f.cfg.Work = w
		w.ch <- Prompt{ID: "p", Text: "x"}
		if failures > 1 {
			close(w.ch)
		}
		return f, w, nil
	}
	t.Run("128 bytes is accepted", func(t *testing.T) {
		f, w, _ := run(128, 5)
		done := f.run(context.Background())
		eventually(t, "the turn", func() bool { return len(w.res()) == 1 })
		if w.res()[0].Outcome != TurnCompleted {
			t.Fatalf("result = %+v", w.res()[0])
		}
		_ = done
	})
	t.Run("129 bytes is refused", func(t *testing.T) {
		f, w, _ := run(129, 1)
		err := waitRun(t, f.run(context.Background()))
		if !errors.Is(err, ErrCrashLoop) {
			t.Fatalf("Run = %v", err)
		}
		if got := w.res(); len(got) != 1 || got[0].Outcome != TurnBlocked {
			t.Fatalf("results = %+v", got)
		}
		if !f.sink.has(EventError, "harness session_new failed") {
			t.Fatalf("events = %v", f.sink.evs())
		}
		if f.logCount("request", "session/prompt") != 0 {
			t.Fatal("a prompt was sent into a session with an unacceptable id")
		}
	})
}

// A session/update notification the client accepts as a message but whose
// params are not a valid update is reported as one refusal each, through the
// supervisor's own path, and the next valid update still flows.
func TestMalformedSessionUpdatesAreRefusedWithoutStoppingTheTurn(t *testing.T) {
	f := newFixture(t, oneTurn(
		step{Op: "raw", Line: `{"jsonrpc":"2.0","method":"session/update","params":[]}`},
		step{Op: "raw", Line: `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-1","update":{}}}`},
		upd("agent_message_chunk", "after"),
	))
	w := newChanWork()
	f.cfg.Work = w
	f.run(context.Background())
	w.ch <- Prompt{ID: "p", Text: "x"}
	eventually(t, "the turn", func() bool { return len(w.res()) == 1 })
	if w.res()[0].Outcome != TurnCompleted {
		t.Fatalf("result = %+v", w.res()[0])
	}
	refused := 0
	var msg bool
	for _, e := range f.sink.evs() {
		if e.Kind == EventRefused && e.Detail == "malformed" {
			refused++
		}
		msg = msg || (e.Kind == EventMessage && e.Text == "after")
	}
	if refused != 2 || !msg {
		t.Fatalf("refused=%d message=%v events=%v", refused, msg, f.sink.evs())
	}
}

// The working directory is held by handle: one swapped for another between the
// first start and a restart is refused, not entered by name.
func TestRestartRefusesASwappedWorkingDirectory(t *testing.T) {
	f := newFixture(t, scenario{Incarnations: []incarnation{{Turns: [][]step{{{Op: "sleep", Code: 600}, {Op: "crash"}}}}, {}}})
	w := newChanWork()
	f.cfg.Work = w
	done := f.run(context.Background())
	w.ch <- Prompt{ID: "p1", Text: "a"}
	eventually(t, "the child to start", func() bool { return f.logCount("start", "") == 1 })
	dir := f.sup.cfg.Dir
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the crash", func() bool { return len(w.res()) == 1 })
	w.ch <- Prompt{ID: "p2", Text: "b"}
	err := waitRun(t, done)
	if !errors.Is(err, ErrDirChanged) {
		t.Fatalf("Run = %v, want ErrDirChanged", err)
	}
	if got := w.res(); len(got) != 2 || got[1].Outcome != TurnNotStarted {
		t.Fatalf("results = %+v", got)
	}
	if f.logCount("start", "") != 1 {
		t.Fatal("a harness was started in the swapped directory")
	}
}

func TestNewResolvesTheWorkingDirectoryOnce(t *testing.T) {
	f := newFixture(t, oneTurn())
	f.cfg.Work = newChanWork()
	real := f.cwd
	link := f.cwd + "-link"
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	f.cfg.Dir = link
	s, err := New(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	want := mustEval(t, real)
	if s.cfg.Dir != want {
		t.Fatalf("session dir = %q, want the resolved %q", s.cfg.Dir, want)
	}
}
