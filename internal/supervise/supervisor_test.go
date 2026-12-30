package supervise

import (
	"context"
	"testing"
	"time"
)

type fakeTarget struct {
	exit       Exit
	restarts   []time.Time
	now        func() time.Time
	onRestart  func()
	inspectErr error
}

func (f *fakeTarget) Inspect(context.Context) (Exit, error) { return f.exit, f.inspectErr }
func (f *fakeTarget) Restart(context.Context) error {
	f.restarts = append(f.restarts, f.now())
	if f.onRestart != nil {
		f.onRestart()
	}
	return nil
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time      { return c.t }
func (c *clock) add(d time.Duration) { c.t = c.t.Add(d) }
func newClock() *clock               { return &clock{t: time.Unix(1_800_000_000, 0)} }
func newSup(t *testing.T, cfg Config, tg *fakeTarget, p *Prober, n Notifier, c *clock) *Supervisor {
	t.Helper()
	tg.now = c.now
	s, err := New(cfg, tg, p, n)
	if err != nil {
		t.Fatal(err)
	}
	s.now = c.now
	return s
}

func TestBackoff(t *testing.T) {
	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second,
		80 * time.Second, 160 * time.Second, 300 * time.Second, 300 * time.Second}
	for i, w := range want {
		if got := Backoff(i + 1); got != w {
			t.Errorf("Backoff(%d) = %v, want %v", i+1, got, w)
		}
	}
}

// The issue's acceptance case: on_failure with max_retries=2 restarts twice
// with backoff, stops, and reports UNRESPONSIVE with restart_count=2 within
// 10s of the last failure.
func TestOnFailureExhaustsBudgetThenUnresponsive(t *testing.T) {
	c := newClock()
	tg := &fakeTarget{exit: Exit{ExitCode: 137, OOMKilled: true}}
	var pushes []Status
	s := newSup(t, Config{Name: "m", Policy: RestartOnFailure, MaxRetries: 2}, tg, nil,
		func(st Status) { pushes = append(pushes, st) }, c)

	start := c.t
	var exhaustedAt time.Time
	for i := 0; i < 120; i++ {
		s.Step(context.Background())
		if s.Status().Health == HealthUnresponsive && exhaustedAt.IsZero() {
			exhaustedAt = c.t
		}
		c.add(time.Second)
	}
	if len(tg.restarts) != 2 {
		t.Fatalf("restarts = %d, want 2", len(tg.restarts))
	}
	if d := tg.restarts[0].Sub(start); d != 5*time.Second {
		t.Errorf("first restart after %v, want 5s", d)
	}
	// The second failure is seen one Step after the first restart.
	if d := tg.restarts[1].Sub(tg.restarts[0]); d != 11*time.Second {
		t.Errorf("second restart %v after the first, want 1s observe + 10s backoff", d)
	}
	if exhaustedAt.IsZero() || exhaustedAt.Sub(tg.restarts[1]) > 10*time.Second {
		t.Fatalf("not unresponsive within 10s of the last restart (at %v)", exhaustedAt)
	}
	st := s.Status()
	if st.RestartCount != 2 || st.LastExitCode == nil || *st.LastExitCode != 137 || !st.OOMKilled {
		t.Fatalf("status = %+v", st)
	}
	if len(pushes) != 1 || pushes[0].Health != HealthUnresponsive || pushes[0].RestartCount != 2 {
		t.Fatalf("pushes = %+v, want one unresponsive push", pushes)
	}
	if st.UnresponsiveSince != exhaustedAt {
		t.Errorf("unresponsive_since = %v, want %v", st.UnresponsiveSince, exhaustedAt)
	}
}

func TestOnFailureCleanExitIsNotRestarted(t *testing.T) {
	c := newClock()
	tg := &fakeTarget{exit: Exit{ExitCode: 0}}
	s := newSup(t, Config{Name: "m", Policy: RestartOnFailure}, tg, nil, nil, c)
	for i := 0; i < 30; i++ {
		s.Step(context.Background())
		c.add(time.Second)
	}
	if len(tg.restarts) != 0 || s.Status().Health != HealthExited {
		t.Fatalf("restarts=%d status=%+v", len(tg.restarts), s.Status())
	}
	// A systemd failure result counts even with exit code 0.
	tg.exit = Exit{SystemdResult: "oom-kill"}
	for i := 0; i < 10; i++ {
		s.Step(context.Background())
		c.add(time.Second)
	}
	if len(tg.restarts) != 1 || s.Status().SystemdResult != "oom-kill" {
		t.Fatalf("restarts=%d status=%+v", len(tg.restarts), s.Status())
	}
}

func TestAlwaysRestartsCleanExit(t *testing.T) {
	c := newClock()
	tg := &fakeTarget{exit: Exit{ExitCode: 0}}
	s := newSup(t, Config{Name: "m", Policy: RestartAlways, MaxRetries: 5}, tg, nil, nil, c)
	for i := 0; i < 6; i++ {
		s.Step(context.Background())
		c.add(time.Second)
	}
	if len(tg.restarts) != 1 {
		t.Fatalf("restarts = %d, want 1", len(tg.restarts))
	}
}

func TestNeverMarksUnresponsive(t *testing.T) {
	c := newClock()
	tg := &fakeTarget{exit: Exit{ExitCode: 1}}
	var pushes int
	s := newSup(t, Config{Name: "m", Policy: RestartNever}, tg, nil, func(Status) { pushes++ }, c)
	s.Step(context.Background())
	if len(tg.restarts) != 0 || s.Status().Health != HealthUnresponsive || pushes != 1 {
		t.Fatalf("restarts=%d status=%+v pushes=%d", len(tg.restarts), s.Status(), pushes)
	}
}

func TestProbeFailuresTriggerRestart(t *testing.T) {
	c := newClock()
	tg := &fakeTarget{exit: Exit{Running: true}}
	healthy := true
	p := NewProber(func(context.Context, []string) (int, error) {
		if healthy {
			return 0, nil
		}
		return 1, nil
	})
	hc := &HealthCheck{Kind: ProbeCommand, Command: []string{"check"}, FailureThreshold: 3}
	s := newSup(t, Config{Name: "m", Policy: RestartOnFailure, Check: hc}, tg, p, nil, c)

	s.Step(context.Background())
	if st := s.Status(); st.Health != HealthHealthy || st.LastHealthCheckAt != c.t {
		t.Fatalf("status = %+v", st)
	}
	healthy = false
	for i := 0; i < 2; i++ {
		c.add(time.Second)
		s.Step(context.Background())
	}
	if st := s.Status(); st.ConsecutiveFailures != 2 || st.Health != HealthHealthy {
		t.Fatalf("below threshold should not act: %+v", st)
	}
	c.add(time.Second)
	s.Step(context.Background())
	if st := s.Status(); st.Health != HealthUnhealthy {
		t.Fatalf("threshold reached: %+v", st)
	}
	c.add(5 * time.Second)
	s.Step(context.Background())
	if len(tg.restarts) != 1 {
		t.Fatalf("restarts = %d, want 1", len(tg.restarts))
	}

	// always restarts on a single failed probe.
	c2 := newClock()
	tg2 := &fakeTarget{exit: Exit{Running: true}}
	s2 := newSup(t, Config{Name: "m", Policy: RestartAlways, Check: hc}, tg2, p, nil, c2)
	s2.Step(context.Background())
	if s2.Status().Health != HealthUnhealthy {
		t.Fatalf("always should act on one failure: %+v", s2.Status())
	}
}

func TestHealthyUptimeResetsBurstButKeepsCount(t *testing.T) {
	c := newClock()
	tg := &fakeTarget{exit: Exit{ExitCode: 1}}
	tg.onRestart = func() { tg.exit = Exit{Running: true} }
	s := newSup(t, Config{Name: "m", Policy: RestartOnFailure, MaxRetries: 1}, tg, nil, nil, c)

	crashAndRecover := func() {
		tg.exit = Exit{ExitCode: 1}
		for i := 0; i < 10 && tg.exit.Running == false; i++ {
			s.Step(context.Background())
			c.add(time.Second)
		}
	}
	crashAndRecover()
	if len(tg.restarts) != 1 {
		t.Fatalf("restarts = %d", len(tg.restarts))
	}
	// Healthy for the reset window.
	for elapsed := time.Duration(0); elapsed <= HealthyResetAfter; elapsed += 30 * time.Second {
		s.Step(context.Background())
		c.add(30 * time.Second)
	}
	crashAndRecover()
	st := s.Status()
	if len(tg.restarts) != 2 || st.RestartCount != 2 || st.Health == HealthUnresponsive {
		t.Fatalf("burst not reset: restarts=%d status=%+v", len(tg.restarts), st)
	}

	// Without the healthy window the budget of one is spent.
	for i := 0; i < 3; i++ {
		s.Step(context.Background())
		c.add(time.Second)
	}
	crashAndRecover()
	if s.Status().Health != HealthUnresponsive || len(tg.restarts) != 2 {
		t.Fatalf("budget should be spent: %+v", s.Status())
	}
}

// Supervision needs nothing from the control plane: a notifier that cannot
// deliver changes nothing, and Status carries accurate counts for the report
// sent on reconnect.
func TestSupervisionIndependentOfControlPlane(t *testing.T) {
	c := newClock()
	tg := &fakeTarget{exit: Exit{ExitCode: 2}}
	attempts := 0
	s := newSup(t, Config{Name: "m", Policy: RestartOnFailure, MaxRetries: 3}, tg, nil,
		func(Status) { attempts++ /* control plane unreachable: dropped */ }, c)
	for i := 0; i < 200; i++ {
		s.Step(context.Background())
		c.add(time.Second)
	}
	st := s.Status()
	if st.RestartCount != 3 || st.Health != HealthUnresponsive || *st.LastExitCode != 2 || attempts != 1 {
		t.Fatalf("status=%+v attempts=%d", st, attempts)
	}
}

func TestInspectErrorIsNotAFailure(t *testing.T) {
	c := newClock()
	tg := &fakeTarget{inspectErr: context.DeadlineExceeded}
	s := newSup(t, Config{Name: "m", Policy: RestartAlways}, tg, nil, nil, c)
	for i := 0; i < 30; i++ {
		s.Step(context.Background())
		c.add(time.Second)
	}
	if len(tg.restarts) != 0 || s.Status().Health != HealthStarting {
		t.Fatalf("restarts=%d status=%+v", len(tg.restarts), s.Status())
	}
}

func TestPushRateLimit(t *testing.T) {
	c := newClock()
	var pushes []time.Time
	s := newSup(t, Config{Name: "m", Policy: RestartNever}, &fakeTarget{exit: Exit{Running: true}}, nil,
		func(Status) { pushes = append(pushes, c.t) }, c)
	s.mu.Lock()
	s.lastPush = c.t
	s.pushPending = true
	s.mu.Unlock()
	c.add(2 * time.Second)
	s.flushPush()
	if len(pushes) != 0 {
		t.Fatal("push within 5s of the last one must be held")
	}
	c.add(3 * time.Second)
	s.flushPush()
	if len(pushes) != 1 {
		t.Fatal("held push should go out once the window passes")
	}
}

func TestConfigValidate(t *testing.T) {
	bad := []Config{
		{Policy: RestartAlways},
		{Name: "m", Policy: "sometimes"},
		{Name: "m", Policy: RestartAlways, MaxRetries: -1},
		{Name: "m", Policy: RestartAlways, Check: &HealthCheck{Kind: ProbeTCP}},
	}
	for i, cfg := range bad {
		if cfg.Validate() == nil {
			t.Errorf("case %d accepted", i)
		}
	}
	if _, err := New(Config{Name: "m", Policy: RestartAlways, Check: &HealthCheck{Kind: ProbeTCP, Port: 1}},
		&fakeTarget{}, nil, nil); err == nil {
		t.Error("check without prober accepted")
	}
}
