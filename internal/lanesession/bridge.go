package lanesession

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/acpsession"
)

// Defaults and bounds.
const (
	DefaultPollInterval      = 3 * time.Second
	DefaultHeartbeatInterval = 30 * time.Second
	DefaultMinStateGap       = time.Second
	DefaultEventInterval     = time.Second
	DefaultEventBatch        = 20
	DefaultEventQueue        = 256
	DefaultReplyQueue        = 16
	// DefaultMaxReplyBytes stays under the platform's 16 KiB message cap.
	DefaultMaxReplyBytes = 15000
	maxEventText         = 2000
	replyTruncatedMarker = "\n[reply truncated]"
)

// Errors a lane run can end with.
var (
	// ErrSupervisedLane: the platform keeps this lane's messages for a channel
	// bridge, so the inbox cannot be claimed here.
	ErrSupervisedLane = errors.New("the platform holds this lane's messages for a channel bridge; its inbox cannot be claimed here")
	// ErrLeaseLost: the session lease could not be re-established.
	ErrLeaseLost = errors.New("the lane's session lease was lost and could not be re-registered")
	// ErrClosed is returned by Next after Close.
	ErrClosed = errors.New("the lane session bridge is closed")
)

// Config configures a Bridge.
type Config struct {
	Lane     string
	Platform Platform
	// ReplyTo, when set, receives every reply instead of the message's sender.
	ReplyTo string
	// EventSessionID is the control-plane session UUID events are appended to.
	// Empty turns event streaming off (heartbeats and replies still flow).
	EventSessionID string

	PollInterval      time.Duration
	HeartbeatInterval time.Duration
	// MinStateGap is the least time between two heartbeats; state changes in
	// between are coalesced into the latest.
	MinStateGap time.Duration
	// EventInterval is the least time between two event appends.
	EventInterval time.Duration
	EventBatch    int
	EventQueue    int
	ReplyQueue    int
	MaxReplyBytes int
	// CallTimeout bounds each platform call made by the background worker.
	CallTimeout time.Duration
	// BackoffInitial and BackoffMax shape the retry delay after a transient
	// inbox failure.
	BackoffInitial, BackoffMax time.Duration

	// Sleep is a test seam for the inbox poll and backoff waits.
	Sleep func(context.Context, time.Duration) error
	// Logf receives short diagnostics. They never carry a credential, a
	// response body or message text.
	Logf func(format string, args ...any)
}

// Stats are counters for diagnostics and tests.
type Stats struct {
	Heartbeats     int
	EventCalls     int
	EventsSent     int
	EventsDropped  int
	Replies        int
	RepliesDropped int
	RepliesFailed  int
	InboxCalls     int
}

type turn struct {
	promptID string
	msgID    string
	to       string
	reply    []byte
	trunc    bool
}

type queuedEvent struct {
	m      map[string]any
	msg    bool // a coalescible assistant message
	turn   int
	textSz int
}

type queuedReply struct {
	to, body, replyTo string
}

// Bridge is the acpsession.WorkSource and acpsession.EventSink of one lane.
type Bridge struct {
	cfg Config

	mu       sync.Mutex
	local    []InboxMessage
	cur      *turn
	state    acpsession.LaneState
	dirty    bool
	lastHB   time.Time
	hbFails  int
	events   []queuedEvent
	dropped  int
	replies  []queuedReply
	lastEv   time.Time
	stats    Stats
	fatalErr error
	started  bool
	closed   bool

	wake    chan struct{}
	closing chan struct{}
	failed  chan struct{}
	workCtx context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	once    sync.Once
}

// New validates cfg and returns a Bridge that has made no request.
func New(cfg Config) (*Bridge, error) {
	if err := checkLane(cfg.Lane); err != nil {
		return nil, err
	}
	if cfg.Platform == nil {
		return nil, errors.New("a platform client is required")
	}
	if cfg.ReplyTo != "" && safeToken(cfg.ReplyTo, maxSenderBytes) == "" {
		return nil, errors.New("invalid reply target")
	}
	if cfg.EventSessionID != "" && !validUUID(cfg.EventSessionID) {
		return nil, errors.New("the event session id must be a UUID")
	}
	d := func(v *time.Duration, def time.Duration) {
		if *v <= 0 {
			*v = def
		}
	}
	d(&cfg.PollInterval, DefaultPollInterval)
	d(&cfg.HeartbeatInterval, DefaultHeartbeatInterval)
	d(&cfg.MinStateGap, DefaultMinStateGap)
	d(&cfg.EventInterval, DefaultEventInterval)
	d(&cfg.CallTimeout, 20*time.Second)
	d(&cfg.BackoffInitial, time.Second)
	d(&cfg.BackoffMax, 30*time.Second)
	if cfg.BackoffMax < cfg.BackoffInitial {
		cfg.BackoffMax = cfg.BackoffInitial
	}
	n := func(v *int, def int) {
		if *v <= 0 {
			*v = def
		}
	}
	n(&cfg.EventBatch, DefaultEventBatch)
	n(&cfg.EventQueue, DefaultEventQueue)
	n(&cfg.ReplyQueue, DefaultReplyQueue)
	n(&cfg.MaxReplyBytes, DefaultMaxReplyBytes)
	if cfg.Sleep == nil {
		cfg.Sleep = sleepCtx
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	b := &Bridge{
		cfg: cfg, wake: make(chan struct{}, 1), closing: make(chan struct{}), failed: make(chan struct{}),
		state: acpsession.LaneState{Kind: acpsession.StateIdle}, dirty: true,
	}
	b.workCtx, b.cancel = context.WithCancel(context.Background())
	return b, nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Start registers the lane's session and starts the background worker. A lane
// that cannot register does not start. A lease held elsewhere is a refusal,
// never taken over.
func (b *Bridge) Start(ctx context.Context) error {
	b.mu.Lock()
	if b.started || b.closed {
		b.mu.Unlock()
		return errors.New("the bridge was already started")
	}
	b.started = true
	b.mu.Unlock()
	delay := b.cfg.BackoffInitial
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		err = b.register(ctx)
		if err == nil || KindOf(err) != KindTransient {
			break
		}
		if serr := b.cfg.Sleep(ctx, delay); serr != nil {
			return serr
		}
		delay *= 2
	}
	if err != nil {
		b.cancel()
		return fmt.Errorf("lane registration failed: %w", err)
	}
	b.wg.Add(1)
	go b.loop()
	return nil
}

func (b *Bridge) register(ctx context.Context) error {
	cctx, cancel := context.WithTimeout(ctx, b.cfg.CallTimeout)
	defer cancel()
	return b.cfg.Platform.Register(cctx, b.cfg.Lane)
}

// Close flushes queued replies and the last state within ctx, stops the worker
// and releases it. Queued events are dropped. It is safe to call more than once.
func (b *Bridge) Close(ctx context.Context) {
	b.once.Do(func() {
		b.mu.Lock()
		b.closed = true
		started := b.started
		b.mu.Unlock()
		close(b.closing)
		defer b.logUnrun("the lane closed")
		if !started {
			b.cancel()
			return
		}
		done := make(chan struct{})
		go func() { b.wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-ctx.Done():
		}
		b.cancel()
	})
}

// Stats returns a copy of the counters.
func (b *Bridge) Stats() Stats {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stats
}

func (b *Bridge) setFatal(err error) {
	b.mu.Lock()
	first := b.fatalErr == nil
	if first {
		b.fatalErr = err
		close(b.failed)
	}
	b.mu.Unlock()
	if first {
		b.logUnrun("the lane ended")
	}
}

// logUnrun reports claimed messages that will never run, rather than dropping
// them silently. They are already claimed on the platform, so they are not
// delivered again.
func (b *Bridge) logUnrun(why string) {
	b.mu.Lock()
	n := len(b.local)
	b.local = nil
	b.mu.Unlock()
	if n > 0 {
		b.cfg.Logf("%s: %d claimed message(s) were not run and will not be delivered again", why, n)
	}
}

// Failed is closed when the lane can no longer continue (for example the
// platform refused its credential). The supervisor's owner should stop it.
func (b *Bridge) Failed() <-chan struct{} { return b.failed }

// Err is why the lane failed; nil until Failed is closed.
func (b *Bridge) Err() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fatalErr
}

func (b *Bridge) poke() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// ---- acpsession.WorkSource ----

// Next implements acpsession.WorkSource. It claims one platform message at a
// time, waiting between empty reads; transient failures back off and retry, and
// a refused credential or a lease that cannot be re-established ends the lane.
func (b *Bridge) Next(ctx context.Context) (acpsession.Prompt, error) {
	delay := b.cfg.BackoffInitial
	leaseFails := 0
	for {
		if err := ctx.Err(); err != nil {
			return acpsession.Prompt{}, err
		}
		b.mu.Lock()
		if b.fatalErr != nil {
			err := b.fatalErr
			b.mu.Unlock()
			return acpsession.Prompt{}, err
		}
		if b.closed {
			b.mu.Unlock()
			return acpsession.Prompt{}, ErrClosed
		}
		if len(b.local) > 0 {
			m := b.local[0]
			b.local = b.local[1:]
			p := b.beginLocked(m)
			b.mu.Unlock()
			return p, nil
		}
		b.stats.InboxCalls++
		b.mu.Unlock()

		cctx, cancel := context.WithTimeout(ctx, b.cfg.CallTimeout)
		in, err := b.cfg.Platform.Inbox(cctx, b.cfg.Lane)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return acpsession.Prompt{}, ctx.Err()
			}
			switch {
			case errors.Is(err, ErrNotProvisioned) || KindOf(err) == KindUnauthorized:
				b.cfg.Logf("inbox refused the lane credential")
				e := fmt.Errorf("the lane credential was refused: %w", err)
				b.setFatal(e)
				return acpsession.Prompt{}, e
			case KindOf(err) == KindRejected:
				// Most likely the lease expired or was replaced: register again.
				leaseFails++
				if leaseFails > 3 || b.register(ctx) != nil {
					b.cfg.Logf("the lane's session lease could not be re-established")
					b.setFatal(ErrLeaseLost)
					return acpsession.Prompt{}, ErrLeaseLost
				}
				continue
			}
			if k := KindOf(err); k == KindProtocol || k == KindTransient {
				b.cfg.Logf("inbox read failed (%s); retrying in %v (a message the platform claimed in a lost response is not delivered again)", k, delay)
			} else {
				b.cfg.Logf("inbox read failed (%s); retrying in %v", k, delay)
			}
			if serr := b.cfg.Sleep(ctx, delay); serr != nil {
				return acpsession.Prompt{}, serr
			}
			if delay *= 2; delay > b.cfg.BackoffMax {
				delay = b.cfg.BackoffMax
			}
			continue
		}
		delay, leaseFails = b.cfg.BackoffInitial, 0
		if in.Supervised {
			b.setFatal(ErrSupervisedLane)
			return acpsession.Prompt{}, ErrSupervisedLane
		}
		if len(in.Messages) > 0 {
			// Every returned message is already claimed: keep all of them.
			b.mu.Lock()
			b.local = append(b.local, in.Messages...)
			b.mu.Unlock()
			continue
		}
		if serr := b.cfg.Sleep(ctx, b.cfg.PollInterval); serr != nil {
			return acpsession.Prompt{}, serr
		}
	}
}

// beginLocked makes m the current turn.
func (b *Bridge) beginLocked(m InboxMessage) acpsession.Prompt {
	to := b.cfg.ReplyTo
	if to == "" {
		if to = m.FromRef; to == "" {
			to = m.From
		}
	}
	id := m.ID
	if id == "" {
		id = "msg-" + strconv.Itoa(b.stats.InboxCalls)
	}
	b.cur = &turn{promptID: id, msgID: m.ID, to: to}
	return acpsession.Prompt{ID: id, Text: m.Body}
}

// Done implements acpsession.WorkSource: it queues the reply (one send, never
// retried) and returns at once.
func (b *Bridge) Done(p acpsession.Prompt, r acpsession.TurnResult) {
	b.mu.Lock()
	t := b.cur
	if t == nil || t.promptID != p.ID {
		b.mu.Unlock()
		return
	}
	b.cur = nil
	if t.to == "" {
		b.mu.Unlock()
		b.cfg.Logf("no reply target for a finished message; no reply sent")
		return
	}
	body := b.replyBody(t, r)
	if len(b.replies) >= b.cfg.ReplyQueue {
		b.stats.RepliesDropped++
		b.mu.Unlock()
		b.cfg.Logf("reply queue full; a reply was dropped")
		return
	}
	b.replies = append(b.replies, queuedReply{to: t.to, body: body, replyTo: t.msgID})
	b.mu.Unlock()
	b.poke()
}

// replyBody builds the reply. A completed turn sends the harness's own text;
// every other outcome sends a fixed sentence, never harness output.
func (b *Bridge) replyBody(t *turn, r acpsession.TurnResult) string {
	switch r.Outcome {
	case acpsession.TurnCompleted:
		text := string(t.reply)
		if text == "" {
			return "The harness finished without any text output."
		}
		if t.trunc {
			text = truncateUTF8(text, b.cfg.MaxReplyBytes-len(replyTruncatedMarker)) + replyTruncatedMarker
		}
		return truncateUTF8(text, b.cfg.MaxReplyBytes)
	case acpsession.TurnCancelled:
		return "The harness stopped before finishing this message."
	case acpsession.TurnFailed:
		return "The harness could not complete this message. It was not retried."
	case acpsession.TurnChildCrashed:
		return "The harness stopped unexpectedly while working on this message. It was not retried."
	case acpsession.TurnBlocked:
		reason := safeToken(r.Reason, 32)
		if reason == "" {
			reason = "blocked"
		}
		return "The harness is blocked (" + reason + ") and did not run this message. It was not retried."
	case acpsession.TurnInvalid:
		return "This message could not be run (it was empty or too large)."
	default:
		return "The harness was not started for this message. It was not retried."
	}
}

// ---- acpsession.EventSink ----

// State implements acpsession.EventSink. The latest state wins; it is never
// dropped for queue space.
func (b *Bridge) State(s acpsession.LaneState) {
	b.mu.Lock()
	if b.state != s {
		b.state = s
		b.dirty = true
	}
	b.mu.Unlock()
	b.poke()
}

// Event implements acpsession.EventSink. It never blocks on the platform.
func (b *Bridge) Event(e acpsession.Event) {
	b.mu.Lock()
	if e.Kind == acpsession.EventMessage && b.cur != nil && e.PromptID == b.cur.promptID {
		b.capture(e.Text)
	}
	if b.cfg.EventSessionID == "" {
		b.mu.Unlock()
		return
	}
	q, ok := mapEvent(e)
	if !ok {
		b.mu.Unlock()
		return
	}
	if q.msg && len(b.events) > 0 {
		last := &b.events[len(b.events)-1]
		if last.msg && last.turn == q.turn && last.textSz+q.textSz <= maxEventText {
			last.m["text"] = last.m["text"].(string) + q.m["text"].(string)
			last.textSz += q.textSz
			b.mu.Unlock()
			return
		}
	}
	if len(b.events) >= b.cfg.EventQueue {
		b.dropped++
		b.stats.EventsDropped++
		b.mu.Unlock()
		return
	}
	b.events = append(b.events, q)
	b.mu.Unlock()
	b.poke()
}

// capture appends harness text to the current reply, bounded.
func (b *Bridge) capture(text string) {
	t := b.cur
	limit := b.cfg.MaxReplyBytes
	if room := limit - len(t.reply); len(text) > room {
		text = text[:max(room, 0)]
		t.trunc = true
	}
	t.reply = append(t.reply, text...)
}

// mapEvent maps a supervisor event to a platform event. No event is ever typed
// tool_result: the platform treats that type as gate evidence.
func mapEvent(e acpsession.Event) (queuedEvent, bool) {
	text := truncateUTF8(e.Text, maxEventText)
	detail := truncateUTF8(e.Detail, 256)
	custom := func(kind string) map[string]any {
		m := map[string]any{"type": "custom", "kind": kind, "turn": e.Turn}
		if detail != "" {
			m["detail"] = detail
		}
		return m
	}
	switch e.Kind {
	case acpsession.EventMessage:
		if text == "" {
			return queuedEvent{}, false
		}
		return queuedEvent{m: map[string]any{"type": "message", "role": "assistant", "text": text, "turn": e.Turn}, msg: true, turn: e.Turn, textSz: len(text)}, true
	case acpsession.EventThought:
		if text == "" {
			return queuedEvent{}, false
		}
		return queuedEvent{m: map[string]any{"type": "reasoning", "text": text, "turn": e.Turn}}, true
	case acpsession.EventTurnStart:
		return queuedEvent{m: map[string]any{"type": "progress", "text": "turn started", "turn": e.Turn}}, true
	case acpsession.EventTurnEnd:
		return queuedEvent{m: map[string]any{"type": "progress", "text": "turn ended: " + detail, "turn": e.Turn}}, true
	case acpsession.EventToolCall, acpsession.EventToolUpdate:
		m := custom(string(e.Kind))
		m["tool_call_id"], m["tool_kind"], m["status"] = safeField(e.ToolCallID), safeField(e.ToolKind), safeField(e.Status)
		return queuedEvent{m: m}, true
	case acpsession.EventPermission:
		m := custom("permission")
		m["tool_kind"] = safeField(e.ToolKind)
		return queuedEvent{m: m}, true
	default:
		return queuedEvent{m: custom(string(e.Kind))}, true
	}
}

func safeField(s string) string { return truncateUTF8(s, 128) }

// ---- background worker ----

// loop is the only goroutine that talks to the platform after Start. It sends,
// in order of priority: a due heartbeat, a queued reply, a due event batch.
func (b *Bridge) loop() {
	defer b.wg.Done()
	for {
		act, wait := b.next(time.Now())
		if act != nil {
			act()
			continue
		}
		t := time.NewTimer(wait)
		select {
		case <-b.wake:
		case <-t.C:
		case <-b.closing:
			t.Stop()
			b.flush()
			return
		}
		t.Stop()
	}
}

// next picks the next action, or returns the time until one is due.
func (b *Bridge) next(now time.Time) (func(), time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	wait := b.cfg.HeartbeatInterval
	narrow := func(d time.Duration) {
		if d < wait {
			wait = d
		}
	}
	// A queued reply goes ahead of a heartbeat, so a platform that is slow to
	// answer heartbeats cannot hold replies back.
	if len(b.replies) > 0 {
		r := b.replies[0]
		b.replies = b.replies[1:]
		return func() { b.sendReply(r) }, 0
	}
	since := now.Sub(b.lastHB)
	gap := b.cfg.MinStateGap
	for i := 0; i < b.hbFails && gap < b.cfg.HeartbeatInterval; i++ {
		gap *= 2 // failed heartbeats back off, up to the fixed interval
	}
	if gap > b.cfg.HeartbeatInterval {
		gap = b.cfg.HeartbeatInterval
	}
	if b.lastHB.IsZero() || (b.dirty && since >= gap) || since >= b.cfg.HeartbeatInterval {
		st := b.state
		b.dirty = false
		b.lastHB = now
		return func() { b.heartbeat(st) }, 0
	}
	if b.dirty {
		narrow(gap - since)
	} else {
		narrow(b.cfg.HeartbeatInterval - since)
	}
	if len(b.events) > 0 || b.dropped > 0 {
		if since := now.Sub(b.lastEv); since >= b.cfg.EventInterval {
			n := min(len(b.events), b.cfg.EventBatch)
			batch := make([]map[string]any, 0, n+1)
			if b.dropped > 0 {
				batch = append(batch, map[string]any{"type": "custom", "kind": "events_dropped", "count": b.dropped})
				b.dropped = 0
			}
			for _, q := range b.events[:n] {
				batch = append(batch, q.m)
			}
			b.events = b.events[n:]
			b.lastEv = now
			return func() { b.appendEvents(batch) }, 0
		} else {
			narrow(b.cfg.EventInterval - since)
		}
	}
	if wait < time.Millisecond {
		wait = time.Millisecond
	}
	return nil, wait
}

func (b *Bridge) callCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(b.workCtx, b.cfg.CallTimeout)
}

func (b *Bridge) heartbeat(st acpsession.LaneState) {
	ctx, cancel := b.callCtx()
	defer cancel()
	err := b.cfg.Platform.Heartbeat(ctx, b.cfg.Lane, Heartbeat{State: string(st.Kind), Reason: st.Reason})
	b.mu.Lock()
	b.stats.Heartbeats++
	if err != nil {
		b.dirty = true // report it again at the next (backed-off) gap
		b.hbFails++
	} else {
		b.hbFails = 0
	}
	b.mu.Unlock()
	if err != nil {
		b.cfg.Logf("heartbeat failed (%s)", KindOf(err))
		b.noteWorkerErr(err)
	}
}

func (b *Bridge) sendReply(r queuedReply) {
	ctx, cancel := b.callCtx()
	defer cancel()
	// One attempt: an uncertain outcome is not replayed.
	err := b.cfg.Platform.Send(ctx, b.cfg.Lane, Outgoing{To: r.to, Body: r.body, ReplyTo: r.replyTo})
	b.mu.Lock()
	if err != nil {
		b.stats.RepliesFailed++
	} else {
		b.stats.Replies++
	}
	b.mu.Unlock()
	if err != nil {
		b.cfg.Logf("reply was not confirmed (%s); it is not retried", KindOf(err))
		b.noteWorkerErr(err)
	}
}

func (b *Bridge) appendEvents(batch []map[string]any) {
	ctx, cancel := b.callCtx()
	defer cancel()
	err := b.cfg.Platform.AppendEvents(ctx, b.cfg.Lane, b.cfg.EventSessionID, batch)
	b.mu.Lock()
	b.stats.EventCalls++
	if err != nil {
		// Not retried: the batch is counted and summarized with the next one.
		b.dropped += len(batch)
		b.stats.EventsDropped += len(batch)
	} else {
		b.stats.EventsSent += len(batch)
	}
	b.mu.Unlock()
	if err != nil {
		b.cfg.Logf("event append failed (%s)", KindOf(err))
		b.noteWorkerErr(err)
	}
}

func (b *Bridge) noteWorkerErr(err error) {
	if errors.Is(err, ErrNotProvisioned) || KindOf(err) == KindUnauthorized {
		b.setFatal(fmt.Errorf("the lane credential was refused: %w", err))
	}
}

// flush sends what is queued at Close: the replies and the last state.
func (b *Bridge) flush() {
	b.mu.Lock()
	st, dirty := b.state, b.dirty
	replies := b.replies
	b.replies = nil
	b.events = nil
	b.mu.Unlock()
	for _, r := range replies {
		b.sendReply(r)
	}
	if dirty {
		b.heartbeat(st)
	}
}
