package lanesession

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

type hbRec struct {
	hb Heartbeat
	at time.Time
}

type evRec struct {
	events []map[string]any
	at     time.Time
}

// fakePlatform records every call; a call blocks while gate is non-nil.
type fakePlatform struct {
	mu          sync.Mutex
	registerErr error
	registers   int
	inbox       []Inbox // served in order; then empty
	inboxErrs   []error // served first
	inboxCalls  int
	hbs         []hbRec
	evs         []evRec
	sends       []Outgoing
	sendErr     error
	gate        chan struct{}
	onRegister  func() error
	hbErr       error
	hbDelay     time.Duration
	hbAttempts  []time.Time
	sendTimes   []time.Time
}

func (f *fakePlatform) wait(ctx context.Context) error {
	f.mu.Lock()
	g := f.gate
	f.mu.Unlock()
	if g == nil {
		return nil
	}
	select {
	case <-g:
		return nil
	case <-ctx.Done():
		return newErr(KindTransient, "gate")
	}
}

func (f *fakePlatform) Register(ctx context.Context, lane string) error {
	f.mu.Lock()
	f.registers++
	err, fn := f.registerErr, f.onRegister
	f.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return err
}

func (f *fakePlatform) Inbox(ctx context.Context, lane string) (Inbox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inboxCalls++
	if len(f.inboxErrs) > 0 {
		e := f.inboxErrs[0]
		f.inboxErrs = f.inboxErrs[1:]
		return Inbox{}, e
	}
	if len(f.inbox) > 0 {
		in := f.inbox[0]
		f.inbox = f.inbox[1:]
		return in, nil
	}
	return Inbox{}, nil
}

func (f *fakePlatform) Heartbeat(ctx context.Context, lane string, hb Heartbeat) error {
	f.mu.Lock()
	f.hbAttempts = append(f.hbAttempts, time.Now())
	delay, herr := f.hbDelay, f.hbErr
	f.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	if herr != nil {
		return herr
	}
	if err := f.wait(ctx); err != nil {
		return err
	}
	f.mu.Lock()
	f.hbs = append(f.hbs, hbRec{hb, time.Now()})
	f.mu.Unlock()
	return nil
}

func (f *fakePlatform) hbAttemptTimes() []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Time(nil), f.hbAttempts...)
}

func (f *fakePlatform) AppendEvents(ctx context.Context, lane, sid string, events []map[string]any) error {
	if err := f.wait(ctx); err != nil {
		return err
	}
	f.mu.Lock()
	f.evs = append(f.evs, evRec{events, time.Now()})
	f.mu.Unlock()
	return nil
}

func (f *fakePlatform) Send(ctx context.Context, lane string, m Outgoing) error {
	if err := f.wait(ctx); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sends = append(f.sends, m)
	f.sendTimes = append(f.sendTimes, time.Now())
	return f.sendErr
}

func (f *fakePlatform) heartbeats() []hbRec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]hbRec(nil), f.hbs...)
}
func (f *fakePlatform) sent() []Outgoing {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Outgoing(nil), f.sends...)
}
func (f *fakePlatform) eventBatches() []evRec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]evRec(nil), f.evs...)
}
func (f *fakePlatform) allEvents() []map[string]any {
	var out []map[string]any
	for _, b := range f.eventBatches() {
		out = append(out, b.events...)
	}
	return out
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

const testUUID = "123e4567-e89b-42d3-a456-426614174000"

// logRec collects log lines.
type logRec struct {
	mu    sync.Mutex
	lines []string
}

func (l *logRec) Logf(f string, a ...any) {
	l.mu.Lock()
	l.lines = append(l.lines, fmt.Sprintf(f, a...))
	l.mu.Unlock()
}
func (l *logRec) all() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := ""
	for _, x := range l.lines {
		s += x + "\n"
	}
	return s
}

func newBridge(t *testing.T, p Platform, mut func(*Config)) *Bridge {
	t.Helper()
	cfg := Config{
		Lane: "lane-a", Platform: p, EventSessionID: testUUID,
		PollInterval: 5 * time.Millisecond, HeartbeatInterval: time.Hour, MinStateGap: time.Millisecond,
		EventInterval: time.Millisecond, BackoffInitial: time.Millisecond, BackoffMax: 4 * time.Millisecond,
		CallTimeout: 2 * time.Second,
	}
	if mut != nil {
		mut(&cfg)
	}
	b, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		b.Close(ctx)
	})
	return b
}

func (f *fakePlatform) registerCount() int { f.mu.Lock(); defer f.mu.Unlock(); return f.registers }
func (f *fakePlatform) inboxCount() int    { f.mu.Lock(); defer f.mu.Unlock(); return f.inboxCalls }
