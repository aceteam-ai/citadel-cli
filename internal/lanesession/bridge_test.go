package lanesession

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/aceteam-ai/citadel-cli/internal/acpsession"
)

func nextWithin(t *testing.T, b *Bridge, d time.Duration) (acpsession.Prompt, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return b.Next(ctx)
}

func msg(id, from, ref, body string) InboxMessage {
	return InboxMessage{ID: id, From: from, FromRef: ref, Body: body}
}

// A lane that cannot register does not start, and nothing runs in the
// background.
func TestStartFailsClosedWhenTheLaneCannotRegister(t *testing.T) {
	for name, tc := range map[string]struct {
		err   error
		tries int
	}{
		"not provisioned": {ErrNotProvisioned, 1},
		"unauthorized":    {newErr(KindUnauthorized, "register"), 1},
		"lease refused":   {newErr(KindRejected, "register"), 1},
		"transient":       {newErr(KindTransient, "register"), 3},
	} {
		t.Run(name, func(t *testing.T) {
			p := &fakePlatform{registerErr: tc.err}
			b := newBridge(t, p, nil)
			err := b.Start(context.Background())
			if err == nil {
				t.Fatal("Start succeeded without a lease")
			}
			if p.registerCount() != tc.tries {
				t.Fatalf("register attempts = %d, want %d", p.registers, tc.tries)
			}
			time.Sleep(30 * time.Millisecond)
			if len(p.heartbeats()) != 0 || p.inboxCount() != 0 {
				t.Fatal("the platform was used after a failed registration")
			}
		})
	}
}

func TestNewRefusesBadConfiguration(t *testing.T) {
	p := &fakePlatform{}
	for name, c := range map[string]Config{
		"bad lane":      {Lane: "Bad Name", Platform: p},
		"no platform":   {Lane: "lane-a"},
		"bad reply to":  {Lane: "lane-a", Platform: p, ReplyTo: "a b"},
		"bad event uid": {Lane: "lane-a", Platform: p, EventSessionID: "lane-a"},
	} {
		if _, err := New(c); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// Each inbox message becomes exactly one prompt; messages that arrive together
// are served one at a time in order, none lost, none repeated.
func TestInboxMessageBecomesExactlyOneTurn(t *testing.T) {
	p := &fakePlatform{inbox: []Inbox{{Messages: []InboxMessage{msg("m1", "ann", "ann~1", "first"), msg("m2", "bob", "", "second")}}}}
	b := newBridge(t, p, nil)
	if err := b.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	p1, err := nextWithin(t, b, 2*time.Second)
	if err != nil || p1.ID != "m1" || p1.Text != "first" {
		t.Fatalf("first = %+v %v", p1, err)
	}
	callsAfterFirst := func() int { p.mu.Lock(); defer p.mu.Unlock(); return p.inboxCalls }()
	b.Done(p1, acpsession.TurnResult{Outcome: acpsession.TurnCompleted})
	p2, err := nextWithin(t, b, 2*time.Second)
	if err != nil || p2.ID != "m2" || p2.Text != "second" {
		t.Fatalf("second = %+v %v", p2, err)
	}
	if callsAfterFirst != 1 {
		t.Fatalf("inbox was read %d times to serve the first message, want 1", callsAfterFirst)
	}
	b.Done(p2, acpsession.TurnResult{Outcome: acpsession.TurnCompleted})
	// Nothing more is pending: no third prompt appears.
	if got, err := nextWithin(t, b, 80*time.Millisecond); err == nil {
		t.Fatalf("an extra prompt appeared: %+v", got)
	}
}

func TestSupervisedLaneEndsTheSource(t *testing.T) {
	p := &fakePlatform{inbox: []Inbox{{Supervised: true}}}
	b := newBridge(t, p, nil)
	_ = b.Start(context.Background())
	if _, err := nextWithin(t, b, 2*time.Second); !errors.Is(err, ErrSupervisedLane) {
		t.Fatalf("err = %v", err)
	}
}

func TestRefusedCredentialEndsTheSourceWithoutRetry(t *testing.T) {
	for _, e := range []error{newErr(KindUnauthorized, "inbox"), ErrNotProvisioned} {
		p := &fakePlatform{inboxErrs: []error{e, e, e}}
		b := newBridge(t, p, nil)
		_ = b.Start(context.Background())
		if _, err := nextWithin(t, b, 2*time.Second); err == nil || !strings.Contains(err.Error(), "refused") {
			t.Fatalf("err = %v", err)
		}
		if p.inboxCount() != 1 {
			t.Fatalf("inbox was retried after a refused credential: %d calls", p.inboxCount())
		}
	}
}

func TestTransientInboxFailuresBackOffAndRecover(t *testing.T) {
	p := &fakePlatform{
		inboxErrs: []error{newErr(KindTransient, "inbox"), newErr(KindTransient, "inbox"), newErr(KindTransient, "inbox")},
		inbox:     []Inbox{{Messages: []InboxMessage{msg("m1", "ann", "", "go")}}},
	}
	var mu sync.Mutex
	var delays []time.Duration
	lg := &logRec{}
	b := newBridge(t, p, func(c *Config) {
		c.Logf = lg.Logf
		c.Sleep = func(ctx context.Context, d time.Duration) error {
			mu.Lock()
			delays = append(delays, d)
			mu.Unlock()
			return ctx.Err()
		}
	})
	_ = b.Start(context.Background())
	got, err := nextWithin(t, b, 2*time.Second)
	if err != nil || got.ID != "m1" {
		t.Fatalf("got %+v %v", got, err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []time.Duration{time.Millisecond, 2 * time.Millisecond, 4 * time.Millisecond}
	if len(delays) < 3 || delays[0] != want[0] || delays[1] != want[1] || delays[2] != want[2] {
		t.Fatalf("delays = %v, want a doubling backoff %v", delays, want)
	}
}

func TestExpiredLeaseReRegistersOnceThenGivesUp(t *testing.T) {
	rej := newErr(KindRejected, "inbox")
	p := &fakePlatform{inboxErrs: []error{rej}, inbox: []Inbox{{Messages: []InboxMessage{msg("m1", "ann", "", "go")}}}}
	b := newBridge(t, p, nil)
	_ = b.Start(context.Background())
	if got, err := nextWithin(t, b, 2*time.Second); err != nil || got.ID != "m1" {
		t.Fatalf("got %+v %v", got, err)
	}
	if p.registerCount() != 2 {
		t.Fatalf("registers = %d, want the start and one re-registration", p.registerCount())
	}
	// A lease that cannot be re-established ends the lane.
	p3 := &fakePlatform{inboxErrs: []error{rej}}
	b3 := newBridge(t, p3, nil)
	_ = b3.Start(context.Background())
	p3.mu.Lock()
	p3.registerErr = newErr(KindRejected, "register")
	p3.mu.Unlock()
	if _, err := nextWithin(t, b3, 2*time.Second); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("err = %v, want ErrLeaseLost", err)
	}
}

// ---- replies ----

func runTurn(t *testing.T, b *Bridge, p *fakePlatform, m InboxMessage, chunks []string, r acpsession.TurnResult) acpsession.Prompt {
	t.Helper()
	p.mu.Lock()
	p.inbox = append(p.inbox, Inbox{Messages: []InboxMessage{m}})
	p.mu.Unlock()
	pr, err := nextWithin(t, b, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	b.Event(acpsession.Event{Kind: acpsession.EventTurnStart, Turn: 1, PromptID: pr.ID})
	for _, c := range chunks {
		b.Event(acpsession.Event{Kind: acpsession.EventMessage, Turn: 1, PromptID: pr.ID, Text: c})
	}
	b.Done(pr, r)
	return pr
}

func TestFinalOutputGoesBackToTheSenderAsOneReply(t *testing.T) {
	p := &fakePlatform{}
	b := newBridge(t, p, nil)
	_ = b.Start(context.Background())
	runTurn(t, b, p, msg("m1", "ann", "ann~7", "hello"), []string{"Hel", "lo ", "back"}, acpsession.TurnResult{Outcome: acpsession.TurnCompleted})
	eventually(t, "the reply", func() bool { return len(p.sent()) == 1 })
	got := p.sent()[0]
	if got.To != "ann~7" || got.Body != "Hello back" || got.ReplyTo != "m1" {
		t.Fatalf("reply = %+v, want to the sender's ref, the concatenated text, reply_to the message id", got)
	}
	// Without a ref the session name is used.
	runTurn(t, b, p, msg("m2", "bob", "", "x"), []string{"ok"}, acpsession.TurnResult{Outcome: acpsession.TurnCompleted})
	eventually(t, "the second reply", func() bool { return len(p.sent()) == 2 })
	if p.sent()[1].To != "bob" {
		t.Fatalf("reply = %+v", p.sent()[1])
	}
}

func TestConfiguredReplyTargetOverridesTheSender(t *testing.T) {
	p := &fakePlatform{}
	b := newBridge(t, p, func(c *Config) { c.ReplyTo = "supervisor" })
	_ = b.Start(context.Background())
	runTurn(t, b, p, msg("m1", "ann", "ann~7", "hi"), []string{"ok"}, acpsession.TurnResult{Outcome: acpsession.TurnCompleted})
	eventually(t, "the reply", func() bool { return len(p.sent()) == 1 })
	if p.sent()[0].To != "supervisor" {
		t.Fatalf("reply = %+v", p.sent()[0])
	}
}

func TestReplyIsBoundedAndUTF8Safe(t *testing.T) {
	p := &fakePlatform{}
	b := newBridge(t, p, func(c *Config) { c.MaxReplyBytes = 1000 })
	_ = b.Start(context.Background())
	chunk := strings.Repeat("é", 400) // 800 bytes
	runTurn(t, b, p, msg("m1", "ann", "", "hi"), []string{chunk, chunk, chunk, chunk}, acpsession.TurnResult{Outcome: acpsession.TurnCompleted})
	eventually(t, "the reply", func() bool { return len(p.sent()) == 1 })
	body := p.sent()[0].Body
	if len(body) > 1000 || !utf8.ValidString(body) || !strings.HasSuffix(body, "[reply truncated]") {
		t.Fatalf("reply: %d bytes valid=%v tail=%q", len(body), utf8.ValidString(body), body[len(body)-20:])
	}
	// The buffer itself is bounded while capturing, not only at the end.
	b.mu.Lock()
	cur := b.cur
	b.mu.Unlock()
	if cur != nil {
		t.Fatal("the turn was not closed")
	}
}

func TestCaptureMemoryIsBoundedDuringAHugeTurn(t *testing.T) {
	p := &fakePlatform{}
	b := newBridge(t, p, func(c *Config) { c.MaxReplyBytes = 500 })
	_ = b.Start(context.Background())
	p.mu.Lock()
	p.inbox = append(p.inbox, Inbox{Messages: []InboxMessage{msg("m1", "ann", "", "hi")}})
	p.mu.Unlock()
	pr, _ := nextWithin(t, b, 2*time.Second)
	for i := 0; i < 5000; i++ {
		b.Event(acpsession.Event{Kind: acpsession.EventMessage, PromptID: pr.ID, Text: strings.Repeat("a", 100)})
	}
	b.mu.Lock()
	n := len(b.cur.reply)
	b.mu.Unlock()
	if n > 500 {
		t.Fatalf("captured %d bytes, bound is 500", n)
	}
}

// A turn that did not complete sends a fixed sentence; nothing the harness
// said is forwarded.
func TestIncompleteTurnsSendFixedTextOnly(t *testing.T) {
	for _, out := range []acpsession.TurnOutcome{acpsession.TurnFailed, acpsession.TurnChildCrashed, acpsession.TurnCancelled,
		acpsession.TurnBlocked, acpsession.TurnInvalid, acpsession.TurnNotStarted} {
		p := &fakePlatform{}
		b := newBridge(t, p, nil)
		_ = b.Start(context.Background())
		runTurn(t, b, p, msg("m1", "ann", "", "hi"), []string{"SECRET-HARNESS-TEXT"}, acpsession.TurnResult{Outcome: out, Reason: "quota_exhausted"})
		eventually(t, "the reply", func() bool { return len(p.sent()) == 1 })
		body := p.sent()[0].Body
		if strings.Contains(body, "SECRET-HARNESS-TEXT") || body == "" {
			t.Errorf("%s: reply = %q", out, body)
		}
		if out == acpsession.TurnBlocked && !strings.Contains(body, "quota_exhausted") {
			t.Errorf("blocked reply = %q", body)
		}
	}
}

func TestReplyIsNeverRetried(t *testing.T) {
	p := &fakePlatform{sendErr: newErr(KindTransient, "send")}
	lg := &logRec{}
	b := newBridge(t, p, func(c *Config) { c.Logf = lg.Logf })
	_ = b.Start(context.Background())
	runTurn(t, b, p, msg("m1", "ann", "", "hi"), []string{"ok"}, acpsession.TurnResult{Outcome: acpsession.TurnCompleted})
	eventually(t, "the failed send", func() bool { return b.Stats().RepliesFailed == 1 })
	time.Sleep(60 * time.Millisecond)
	if n := len(p.sent()); n != 1 {
		t.Fatalf("the reply was sent %d times", n)
	}
	if !strings.Contains(lg.all(), "not retried") {
		t.Fatalf("the failure was not logged: %q", lg.all())
	}
}

func TestCloseFlushesQueuedRepliesAndTheLastState(t *testing.T) {
	p := &fakePlatform{}
	b := newBridge(t, p, func(c *Config) { c.MinStateGap = time.Hour; c.HeartbeatInterval = time.Hour })
	_ = b.Start(context.Background())
	eventually(t, "the first heartbeat", func() bool { return len(p.heartbeats()) == 1 })
	runTurn(t, b, p, msg("m1", "ann", "", "hi"), []string{"done"}, acpsession.TurnResult{Outcome: acpsession.TurnCompleted})
	b.State(acpsession.LaneState{Kind: acpsession.StateBlocked, Reason: "quota_exhausted"})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	b.Close(ctx)
	if len(p.sent()) != 1 {
		t.Fatalf("sent = %v", p.sent())
	}
	hbs := p.heartbeats()
	if last := hbs[len(hbs)-1].hb; last.State != "blocked" || last.Reason != "quota_exhausted" {
		t.Fatalf("last heartbeat = %+v", last)
	}
}

// ---- heartbeats ----

func TestHeartbeatsReportStateAndBlockReason(t *testing.T) {
	p := &fakePlatform{}
	b := newBridge(t, p, nil)
	_ = b.Start(context.Background())
	eventually(t, "the initial idle heartbeat", func() bool { return len(p.heartbeats()) >= 1 })
	if hb := p.heartbeats()[0].hb; hb.State != "idle" {
		t.Fatalf("first heartbeat = %+v", hb)
	}
	for _, st := range []acpsession.LaneState{
		{Kind: acpsession.StateBusy},
		{Kind: acpsession.StateBlocked, Reason: acpsession.BlockedQuota},
		{Kind: acpsession.StateBlocked, Reason: acpsession.BlockedAuth},
		{Kind: acpsession.StateBlocked, Reason: acpsession.BlockedCrashLoop},
		{Kind: acpsession.StateIdle},
	} {
		n := len(p.heartbeats())
		b.State(st)
		eventually(t, "a heartbeat for "+string(st.Kind), func() bool { return len(p.heartbeats()) > n })
		got := p.heartbeats()[len(p.heartbeats())-1].hb
		if got.State != string(st.Kind) || got.Reason != st.Reason {
			t.Fatalf("heartbeat for %+v = %+v", st, got)
		}
	}
}

func TestHeartbeatRepeatsOnAFixedInterval(t *testing.T) {
	p := &fakePlatform{}
	b := newBridge(t, p, func(c *Config) { c.HeartbeatInterval = 30 * time.Millisecond })
	_ = b.Start(context.Background())
	eventually(t, "three periodic heartbeats with no state change", func() bool { return len(p.heartbeats()) >= 3 })
	for _, h := range p.heartbeats() {
		if h.hb.State != "idle" {
			t.Fatalf("heartbeat = %+v", h.hb)
		}
	}
}

// State flips faster than the minimum gap are coalesced into the latest state;
// the platform sees few heartbeats, and the last one is the final state.
func TestStateChangesAreRateLimitedAndLatestWins(t *testing.T) {
	p := &fakePlatform{}
	b := newBridge(t, p, func(c *Config) { c.MinStateGap = 100 * time.Millisecond })
	_ = b.Start(context.Background())
	eventually(t, "the first heartbeat", func() bool { return len(p.heartbeats()) == 1 })
	start := time.Now()
	for i := 0; i < 200; i++ {
		k := acpsession.StateBusy
		if i%2 == 1 {
			k = acpsession.StateIdle
		}
		b.State(acpsession.LaneState{Kind: k})
	}
	b.State(acpsession.LaneState{Kind: acpsession.StateBlocked, Reason: acpsession.BlockedQuota})
	eventually(t, "the final state", func() bool {
		h := p.heartbeats()
		return h[len(h)-1].hb.State == "blocked"
	})
	hbs := p.heartbeats()
	if max := int(time.Since(start)/(100*time.Millisecond)) + 2; len(hbs) > max {
		t.Fatalf("%d heartbeats in %v with a 100ms gap", len(hbs), time.Since(start))
	}
}

// ---- events ----

func TestEventMappingNeverUsesToolResult(t *testing.T) {
	p := &fakePlatform{}
	b := newBridge(t, p, nil)
	_ = b.Start(context.Background())
	for _, k := range []acpsession.EventKind{acpsession.EventTurnStart, acpsession.EventMessage, acpsession.EventThought, acpsession.EventToolCall,
		acpsession.EventToolUpdate, acpsession.EventPlan, acpsession.EventPermission, acpsession.EventOther, acpsession.EventRefused,
		acpsession.EventError, acpsession.EventTruncated, acpsession.EventChildStart, acpsession.EventChildExit, acpsession.EventBackoff,
		acpsession.EventStopping, acpsession.EventSessionOpen, acpsession.EventTurnEnd} {
		b.Event(acpsession.Event{Kind: k, Turn: 1, Text: "t", ToolCallID: "c1", ToolKind: "read", Status: "done", Detail: "d"})
	}
	eventually(t, "the events", func() bool { return len(p.allEvents()) >= 17 })
	types := map[string]bool{}
	for _, e := range p.allEvents() {
		ty, _ := e["type"].(string)
		types[ty] = true
		if ty == "tool_result" || e["tool_name"] != nil {
			t.Fatalf("event %v would look like gate evidence", e)
		}
	}
	for _, want := range []string{"message", "reasoning", "progress", "custom"} {
		if !types[want] {
			t.Errorf("no %q event in %v", want, types)
		}
	}
}

func TestMessageChunksAreCoalesced(t *testing.T) {
	p := &fakePlatform{}
	b := newBridge(t, p, func(c *Config) { c.EventInterval = time.Hour })
	_ = b.Start(context.Background())
	for i := 0; i < 50; i++ {
		b.Event(acpsession.Event{Kind: acpsession.EventMessage, Turn: 1, Text: "ab"})
	}
	b.mu.Lock()
	n := len(b.events)
	b.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d queued events for 50 chunks of one message", n)
	}
}

func TestNoEventSessionMeansNoEventCalls(t *testing.T) {
	p := &fakePlatform{}
	b := newBridge(t, p, func(c *Config) { c.EventSessionID = "" })
	_ = b.Start(context.Background())
	for i := 0; i < 20; i++ {
		b.Event(acpsession.Event{Kind: acpsession.EventToolCall, Turn: 1})
	}
	time.Sleep(50 * time.Millisecond)
	if len(p.eventBatches()) != 0 {
		t.Fatal("events were appended without a control-plane session id")
	}
}

// Events are rate limited into bounded batches, and what the bounded queue
// cannot hold is dropped and reported once as a count.
func TestEventsAreRateLimitedBatchedAndDroppedWithASummary(t *testing.T) {
	p := &fakePlatform{}
	b := newBridge(t, p, func(c *Config) { c.EventInterval = 80 * time.Millisecond; c.EventBatch = 10; c.EventQueue = 25 })
	_ = b.Start(context.Background())
	eventually(t, "the first heartbeat", func() bool { return len(p.heartbeats()) == 1 })
	start := time.Now()
	for i := 0; i < 1000; i++ {
		b.Event(acpsession.Event{Kind: acpsession.EventToolCall, Turn: 1, ToolCallID: "c"})
	}
	eventually(t, "the queue to drain", func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return len(b.events) == 0
	})
	batches := p.eventBatches()
	if max := int(time.Since(start)/(80*time.Millisecond)) + 2; len(batches) > max {
		t.Fatalf("%d appends in %v with an 80ms interval", len(batches), time.Since(start))
	}
	var tool, dropped int
	for i, bt := range batches {
		if len(bt.events) > 11 { // a batch plus its summary
			t.Fatalf("batch %d has %d events", i, len(bt.events))
		}
		for _, e := range bt.events {
			if e["kind"] == "events_dropped" {
				dropped += e["count"].(int)
			} else {
				tool++
			}
		}
	}
	// One more append carries the summary of what was dropped meanwhile.
	eventually(t, "the drop summary", func() bool {
		dropped = 0
		tool = 0
		for _, e := range p.allEvents() {
			if e["kind"] == "events_dropped" {
				dropped += e["count"].(int)
			} else {
				tool++
			}
		}
		return dropped > 0 && tool+dropped == 1000
	})
}

// A platform that does not answer cannot block the supervisor's sink or work
// source: the callbacks return at once, and the overflow is counted.
func TestSlowPlatformNeverBlocksTheSupervisor(t *testing.T) {
	p := &fakePlatform{gate: make(chan struct{})}
	b := newBridge(t, p, func(c *Config) { c.EventQueue = 10; c.ReplyQueue = 2; c.CallTimeout = 30 * time.Second })
	if err := b.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.inbox = []Inbox{{Messages: []InboxMessage{msg("m1", "ann", "", "a"), msg("m2", "ann", "", "b"), msg("m3", "ann", "", "c"), msg("m4", "ann", "", "d")}}}
	p.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 4; i++ {
			pr, err := b.Next(context.Background())
			if err != nil {
				t.Error(err)
				return
			}
			for j := 0; j < 5000; j++ {
				b.Event(acpsession.Event{Kind: acpsession.EventToolCall, Turn: i + 1})
				b.State(acpsession.LaneState{Kind: acpsession.StateBusy})
			}
			b.Done(pr, acpsession.TurnResult{Outcome: acpsession.TurnCompleted})
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the supervisor-side callbacks blocked on a platform that does not answer")
	}
	st := b.Stats()
	if st.EventsDropped < 4*5000-4*10 {
		t.Fatalf("dropped = %d", st.EventsDropped)
	}
	// Once the platform answers, a single summary reports the drops.
	close(p.gate)
	eventually(t, "the drop summary", func() bool {
		for _, e := range p.allEvents() {
			if e["kind"] == "events_dropped" {
				return true
			}
		}
		return false
	})
}

// A heartbeat the platform keeps refusing is retried with a growing delay.

func TestFailedHeartbeatsBackOff(t *testing.T) {
	p := &fakePlatform{hbErr: newErr(KindTransient, "heartbeat"), hbDelay: 60 * time.Millisecond}
	b := newBridge(t, p, func(c *Config) { c.MinStateGap = 10 * time.Millisecond; c.HeartbeatInterval = time.Hour })
	_ = b.Start(context.Background())
	runTurn(t, b, p, msg("m1", "ann", "", "hi"), []string{"ok"}, acpsession.TurnResult{Outcome: acpsession.TurnCompleted})
	eventually(t, "the reply", func() bool { return len(p.sent()) == 1 })
	time.Sleep(600 * time.Millisecond)
	attempts := p.hbAttemptTimes()
	// A 10ms base gap and 60ms calls would make about ten attempts in 600ms
	// without backoff; doubling keeps it to a handful.
	if len(attempts) > 6 {
		t.Fatalf("%d heartbeat attempts in about 600ms: no backoff", len(attempts))
	}
}

// A queued reply is sent before a due heartbeat is even attempted.
func TestQueuedReplyIsSentBeforeADueHeartbeat(t *testing.T) {
	p := &fakePlatform{}
	b := newBridge(t, p, func(c *Config) { c.MinStateGap = time.Hour; c.HeartbeatInterval = time.Hour })
	b.mu.Lock()
	b.replies = append(b.replies, queuedReply{to: "ann", body: "r", replyTo: "m1"})
	b.mu.Unlock()
	act, _ := b.next(time.Now()) // the first heartbeat is due too (never sent)
	if act == nil {
		t.Fatal("nothing to do")
	}
	act()
	if len(p.sent()) != 1 || len(p.hbAttemptTimes()) != 0 {
		t.Fatalf("the first action was not the reply: sent=%d heartbeats=%d", len(p.sent()), len(p.hbAttemptTimes()))
	}
}

// A credential refused mid-turn (here by a heartbeat) fails the lane at once:
// Failed closes without waiting for the next Next.
func TestRefusedCredentialInTheWorkerFailsTheLanePromptly(t *testing.T) {
	p := &fakePlatform{hbErr: newErr(KindUnauthorized, "heartbeat")}
	b := newBridge(t, p, nil)
	_ = b.Start(context.Background())
	select {
	case <-b.Failed():
	case <-time.After(2 * time.Second):
		t.Fatal("the lane kept going after the platform refused its credential")
	}
	if err := b.Err(); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("Err = %v", err)
	}
}

// Messages that were claimed but will not run are logged, not dropped silently.
func TestClaimedMessagesThatWillNotRunAreLogged(t *testing.T) {
	for _, how := range []string{"close", "fatal"} {
		t.Run(how, func(t *testing.T) {
			p := &fakePlatform{inbox: []Inbox{{Messages: []InboxMessage{msg("m1", "ann", "", "a"), msg("m2", "ann", "", "b"), msg("m3", "ann", "", "c")}}}}
			lg := &logRec{}
			b := newBridge(t, p, func(c *Config) { c.Logf = lg.Logf })
			_ = b.Start(context.Background())
			if _, err := nextWithin(t, b, 2*time.Second); err != nil {
				t.Fatal(err)
			}
			if how == "close" {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				b.Close(ctx)
			} else {
				b.setFatal(errors.New("boom"))
			}
			if !strings.Contains(lg.all(), "2 claimed message(s) were not run") {
				t.Fatalf("log = %q", lg.all())
			}
		})
	}
}
