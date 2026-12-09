package acpsession

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/acpclient"
	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
)

// Backoff is the restart policy. The delay before restart n (n starting at 1
// for the first consecutive failure) is Initial doubled n-1 times, capped at
// Max. A child that stayed up for StableAfter before failing, or a turn that
// completed, resets the count. After MaxConsecutiveFailures the supervisor
// gives up with ErrCrashLoop.
type Backoff struct {
	Initial                time.Duration
	Max                    time.Duration
	StableAfter            time.Duration
	MaxConsecutiveFailures int
}

// Config is everything a Supervisor needs. Entry, Binary, Identity, Dir, Work
// and Sink are required; the rest have defaults.
type Config struct {
	Entry *harnessregistry.Entry
	// Binary is the absolute, already-checked path of the harness executable.
	Binary string
	// Identity is the OS identity the harness runs as, and so where its seat is.
	Identity Identity
	// Dir is the absolute working directory of the child and of the session.
	Dir string

	Work   WorkSource
	Sink   EventSink
	Policy PermissionPolicy // nil means DenyAll
	// Classify turns a failure into a block reason; nil never blocks.
	Classify BlockClassifier

	Starter Starter // nil means NewStarter()
	Backoff Backoff

	InitTimeout time.Duration
	TurnTimeout time.Duration
	// ReplyTimeout and NotifyTimeout bound how long a write to the harness may
	// wait for it to read; zero means the acpclient defaults (10s and 2s).
	ReplyTimeout  time.Duration
	NotifyTimeout time.Duration
	StopGrace     time.Duration
	QuotaCooldown time.Duration
	// MaxEventsPerTurn bounds the harness-driven events of one turn;
	// MaxIdleEvents bounds them per IdleWindow while no turn is running.
	MaxEventsPerTurn int
	MaxIdleEvents    int
	IdleWindow       time.Duration

	// Sleep and Now are test seams.
	Sleep func(context.Context, time.Duration) error
	Now   func() time.Time
}

// Supervisor drives one harness session. Run is not safe to call twice.
type Supervisor struct {
	cfg  Config
	args []string
	dir  *Dir

	sinkMu sync.Mutex
	state  LaneState

	mu            sync.Mutex
	turn          int
	promptID      string
	turnActive    bool
	turnEvents    int
	truncated     bool
	idleStart     time.Time
	idleEvents    int
	idleTruncated bool
	child         *child
	failures      int
	lastFailure   time.Time
}

// New validates cfg and returns a Supervisor. The child's argv is the registry
// code table's row for the entry and nothing else.
func New(cfg Config) (*Supervisor, error) {
	e := cfg.Entry
	if e == nil {
		return nil, errors.New("no registry entry")
	}
	if err := e.Validate(); err != nil {
		return nil, errors.New("the registry entry fails validation")
	}
	if e.AuthMode() != harnessregistry.AuthSeat {
		return nil, ErrNotSeat
	}
	args, ok := e.ACPLaunchArgs()
	if !ok {
		return nil, fmt.Errorf("harness %s does not declare ACP support", e.ID)
	}
	if !filepath.IsAbs(cfg.Binary) || !filepath.IsAbs(cfg.Dir) {
		return nil, errors.New("binary and working directory must be absolute")
	}
	if err := cfg.Identity.Validate(); err != nil {
		return nil, err
	}
	if cfg.Work == nil || cfg.Sink == nil {
		return nil, errors.New("a work source and an event sink are required")
	}
	dir, err := OpenDir(cfg.Dir)
	if err != nil {
		return nil, fmt.Errorf("working directory: %w", err)
	}
	// From here on the directory is only ever entered by its resolved path, and
	// is re-verified against the handle each time a child is started.
	cfg.Dir = dir.Path
	if cfg.Policy == nil {
		cfg.Policy = DenyAll{}
	}
	if cfg.Starter == nil {
		st, err := NewStarter()
		if err != nil {
			_ = dir.Close()
			return nil, err
		}
		cfg.Starter = st
	}
	b := &cfg.Backoff
	if b.Initial <= 0 {
		b.Initial = time.Second
	}
	if b.Max < b.Initial {
		b.Max = 60 * time.Second
		if b.Max < b.Initial {
			b.Max = b.Initial
		}
	}
	if b.StableAfter <= 0 {
		b.StableAfter = 60 * time.Second
	}
	if b.MaxConsecutiveFailures <= 0 {
		b.MaxConsecutiveFailures = 5
	}
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&cfg.InitTimeout, 30*time.Second)
	def(&cfg.TurnTimeout, 30*time.Minute)
	def(&cfg.StopGrace, 5*time.Second)
	def(&cfg.QuotaCooldown, 15*time.Minute)
	if cfg.MaxEventsPerTurn <= 0 {
		cfg.MaxEventsPerTurn = 4096
	}
	if cfg.MaxIdleEvents <= 0 {
		cfg.MaxIdleEvents = 256
	}
	def(&cfg.IdleWindow, time.Minute)
	if cfg.Sleep == nil {
		cfg.Sleep = sleepCtx
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Supervisor{cfg: cfg, args: args, dir: dir}, nil
}

// Close releases the held working-directory handle. Run does it on return; it
// is for a supervisor that was created and never run, and is safe to repeat.
func (s *Supervisor) Close() error { return s.dir.Close() }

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

// ---- sink plumbing ----

func (s *Supervisor) emit(e Event) {
	s.mu.Lock()
	if e.Turn == 0 {
		e.Turn = s.turn
	}
	if e.PromptID == "" && s.turnActive {
		e.PromptID = s.promptID
	}
	s.mu.Unlock()
	s.sinkMu.Lock()
	defer s.sinkMu.Unlock()
	s.cfg.Sink.Event(e)
}

func (s *Supervisor) setState(k LaneStateKind, reason string) {
	s.sinkMu.Lock()
	defer s.sinkMu.Unlock()
	next := LaneState{Kind: k, Reason: reason}
	if s.state == next {
		return
	}
	s.state = next
	s.cfg.Sink.State(next)
}

func (s *Supervisor) onRefused(r acpclient.Refusal) {
	s.childEvent(Event{Kind: EventRefused, Detail: string(r)})
}

// ---- child ----

// child is one running harness process and its ACP connection. It is also the
// acpclient.Handler for that connection, so a message can only ever be handled
// against the session it belongs to.
type child struct {
	s       *Supervisor
	proc    Proc
	client  *acpclient.Client
	started time.Time

	mu        sync.Mutex
	sessionID string
	unusable  bool
}

// markUnusable records that the child can no longer be trusted to take turns
// (its stdin was closed to unblock a stuck write, or it ignored a cancel). It
// never calls the sink, so it is safe from the client's abort path.
func (c *child) markUnusable() {
	c.mu.Lock()
	c.unusable = true
	c.mu.Unlock()
}

func (c *child) isUnusable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.unusable
}

func (c *child) session() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionID
}

// Notification implements acpclient.Handler.
func (c *child) Notification(method string, params json.RawMessage) {
	s := c.s
	if method != "session/update" {
		s.childEvent(Event{Kind: EventOther, Detail: sanitizeName(method)})
		return
	}
	u, err := acpclient.ParseUpdate(params)
	if err != nil {
		s.childEvent(Event{Kind: EventRefused, Detail: string(acpclient.RefusedMalformed)})
		return
	}
	if sid := c.session(); sid == "" || u.SessionID != sid {
		s.childEvent(Event{Kind: EventRefused, Detail: "session_mismatch"})
		return
	}
	ev := Event{Text: u.Text, ToolCallID: u.ToolCallID, ToolKind: u.ToolKind, Status: u.Status}
	switch u.Kind {
	case acpclient.KindMessage:
		ev.Kind = EventMessage
	case acpclient.KindThought:
		ev.Kind = EventThought
	case acpclient.KindToolCall:
		ev.Kind, ev.Detail = EventToolCall, u.Title
	case acpclient.KindToolDone:
		ev.Kind = EventToolUpdate
	case acpclient.KindPlan:
		ev.Kind, ev.Detail = EventPlan, fmt.Sprintf("%d entries", u.PlanEntries)
	default:
		ev.Kind, ev.Detail = EventOther, u.RawKind
	}
	s.childEvent(ev)
}

// childEvent reports an event the child caused (an update, a refusal, an
// unknown notification, a permission request). Every one is counted: against
// MaxEventsPerTurn during a turn, and against MaxIdleEvents per IdleWindow
// while idle. Past the bound the rest are dropped and one summary event is
// reported, so a misbehaving harness cannot turn its own output into unbounded
// event volume. Supervisor-originated events (turn start and end, child
// start and exit, errors) are not counted.
func (s *Supervisor) childEvent(e Event) {
	s.mu.Lock()
	var over, first bool
	var limit int
	if s.turnActive {
		limit = s.cfg.MaxEventsPerTurn
		s.turnEvents++
		over = s.turnEvents > limit
		first = over && !s.truncated
		if first {
			s.truncated = true
		}
	} else {
		limit = s.cfg.MaxIdleEvents
		now := s.cfg.Now()
		if s.idleEvents == 0 || now.Sub(s.idleStart) >= s.cfg.IdleWindow {
			s.idleStart, s.idleEvents, s.idleTruncated = now, 0, false
		}
		s.idleEvents++
		over = s.idleEvents > limit
		first = over && !s.idleTruncated
		if first {
			s.idleTruncated = true
		}
	}
	s.mu.Unlock()
	if first {
		s.emit(Event{Kind: EventTruncated, Detail: fmt.Sprintf("more than %d harness-driven events; the rest are dropped", limit)})
	}
	if !over {
		s.emit(e)
	}
}

// Request implements acpclient.Handler. Only session/request_permission is
// served: no fs or terminal capability is advertised, so anything else is
// method-not-found.
func (c *child) Request(_ context.Context, method string, params json.RawMessage) (any, *acpclient.RPCError) {
	s := c.s
	if method != "session/request_permission" {
		return nil, &acpclient.RPCError{Code: acpclient.CodeMethodNotFound, Message: "method not found"}
	}
	req, err := acpclient.ParsePermissionRequest(params)
	if err != nil {
		return nil, &acpclient.RPCError{Code: acpclient.CodeInvalidParams, Message: "invalid permission request"}
	}
	s.mu.Lock()
	active := s.turnActive
	s.mu.Unlock()
	if !active || req.SessionID != c.session() {
		s.childEvent(Event{Kind: EventPermission, ToolCallID: req.ToolCall.ToolCallID, ToolKind: req.ToolCall.Kind, Detail: "cancelled"})
		return acpclient.Cancelled(), nil
	}
	resp, detail := decide(s.cfg.Policy.Allow(req), req.Options)
	s.childEvent(Event{Kind: EventPermission, ToolCallID: req.ToolCall.ToolCallID, ToolKind: req.ToolCall.Kind, Detail: detail})
	return resp, nil
}

func truncateText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}

func sanitizeName(s string) string {
	if len(s) > 64 {
		s = s[:64]
	}
	b := []byte(s)
	for i, c := range b {
		if c < 0x20 || c >= 0x7f {
			b[i] = '?'
		}
	}
	return string(b)
}

type setupError struct {
	stage  string
	reason string
	err    error
}

func (e *setupError) Error() string { return "harness " + e.stage + " failed" }
func (e *setupError) Unwrap() error { return e.err }

// startChild starts the harness, initializes ACP and opens the session. On any
// error the child is already stopped.
func (s *Supervisor) startChild(ctx context.Context) (*child, error) {
	if err := s.dir.Recheck(); err != nil {
		return nil, &setupError{stage: "directory", err: err}
	}
	proc, err := s.cfg.Starter.Start(Spec{Path: s.cfg.Binary, Args: append([]string(nil), s.args...), Env: s.cfg.Identity.Env(), Dir: s.cfg.Dir})
	if err != nil {
		return nil, &setupError{stage: "start", err: err}
	}
	s.emit(Event{Kind: EventChildStart})
	c := &child{s: s, proc: proc, started: s.cfg.Now()}
	c.client = acpclient.New(proc.Stdout(), proc.Stdin(), acpclient.Options{
		Handler: c, OnRefused: s.onRefused,
		ReplyTimeout: s.cfg.ReplyTimeout, NotifyTimeout: s.cfg.NotifyTimeout,
		// A write that had to be abandoned means the harness stopped reading.
		// Closing its stdin frees the writer; the child is then no use for
		// further turns and is replaced (with backoff) before the next one.
		Abort: func() { c.markUnusable(); _ = proc.Stdin().Close() },
	})
	c.client.Start(context.Background())

	fail := func(stage, reason string, err error) (*child, error) {
		s.stopChild(c)
		return nil, &setupError{stage: stage, reason: reason, err: err}
	}
	ictx, cancel := context.WithTimeout(ctx, s.cfg.InitTimeout)
	defer cancel()
	var init acpclient.InitializeResult
	if err := c.client.Call(ictx, "initialize", acpclient.InitializeParams{
		ProtocolVersion: acpclient.ProtocolVersion,
		ClientInfo:      acpclient.Info{Name: "citadel-lane", Version: "1"},
	}, &init); err != nil {
		return fail("initialize", "", err)
	}
	if init.ProtocolVersion != acpclient.ProtocolVersion {
		return fail("initialize", "", errors.New("protocol version mismatch"))
	}
	var ns acpclient.NewSessionResult
	if err := c.client.Call(ictx, "session/new", acpclient.NewSessionParams{Cwd: s.cfg.Dir, McpServers: []json.RawMessage{}}, &ns); err != nil {
		reason := ""
		var re *acpclient.RPCError
		if errors.As(err, &re) {
			reason = s.classify(Failure{Stage: "session_new", Err: re})
		}
		return fail("session_new", reason, err)
	}
	if ns.SessionID == "" || len(ns.SessionID) > 128 {
		return fail("session_new", "", errors.New("no session id"))
	}
	c.mu.Lock()
	c.sessionID = ns.SessionID
	c.mu.Unlock()
	s.emit(Event{Kind: EventSessionOpen})
	return c, nil
}

func (s *Supervisor) classify(f Failure) string {
	if s.cfg.Classify == nil {
		return ""
	}
	switch r := s.cfg.Classify(f); r {
	case BlockedQuota, BlockedAuth:
		return r
	}
	return ""
}

// stopChild ends a child: TERM to its group, a grace period, then KILL, then
// the pipes are closed. It is safe on nil and more than once.
func (s *Supervisor) stopChild(c *child) {
	if c == nil {
		return
	}
	select {
	case <-c.proc.Done():
	default:
		_ = c.proc.Terminate()
		t := time.NewTimer(s.cfg.StopGrace)
		select {
		case <-c.proc.Done():
		case <-t.C:
			_ = c.proc.Kill()
		}
		t.Stop()
		select {
		case <-c.proc.Done():
		case <-time.After(10 * time.Second):
		}
	}
	_ = c.proc.Stdin().Close()
	_ = c.proc.Stdout().Close()
}

// ---- failure bookkeeping ----

func (s *Supervisor) noteFailure(c *child) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c != nil && s.cfg.Now().Sub(c.started) >= s.cfg.Backoff.StableAfter {
		s.failures = 0
	}
	s.failures++
	s.lastFailure = s.cfg.Now()
}

func (s *Supervisor) resetFailures() {
	s.mu.Lock()
	s.failures = 0
	s.mu.Unlock()
}

func (s *Supervisor) backoffDelay() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failures == 0 {
		return 0
	}
	b := s.cfg.Backoff
	d := b.Initial
	for i := 1; i < s.failures && d < b.Max; i++ {
		d *= 2
	}
	if d > b.Max {
		d = b.Max
	}
	if el := s.cfg.Now().Sub(s.lastFailure); el > 0 {
		d -= el
	}
	if d < 0 {
		d = 0
	}
	return d
}

func exitDetail(x ExitInfo) string {
	if x.Signaled {
		return "signaled"
	}
	return fmt.Sprintf("exit=%d", x.Code)
}

// ensureChild returns a running, initialized child, starting one (after the
// backoff delay) when there is none.
func (s *Supervisor) ensureChild(ctx context.Context) (*child, error) {
	for {
		s.mu.Lock()
		c := s.child
		s.mu.Unlock()
		if c != nil {
			select {
			case <-c.proc.Done():
				// It died while idle.
				s.emit(Event{Kind: EventChildExit, Detail: exitDetail(c.proc.Exit())})
				s.stopChild(c)
				s.setChild(nil)
				s.noteFailure(c)
				c = nil
			default:
				if !c.isUnusable() {
					return c, nil
				}
				// It is alive but its stdin was closed to free a stuck write (or
				// it was abandoned): replace it, counted as a failure so the
				// backoff and the crash-loop limit apply.
				s.emit(Event{Kind: EventChildExit, Detail: "unusable"})
				s.stopChild(c)
				s.setChild(nil)
				s.noteFailure(c)
				c = nil
			}
		}
		s.mu.Lock()
		failures := s.failures
		s.mu.Unlock()
		if failures >= s.cfg.Backoff.MaxConsecutiveFailures {
			s.setState(StateBlocked, BlockedCrashLoop)
			return nil, ErrCrashLoop
		}
		if d := s.backoffDelay(); d > 0 {
			s.emit(Event{Kind: EventBackoff, Detail: d.String()})
			if err := s.cfg.Sleep(ctx, d); err != nil {
				return nil, err
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		nc, err := s.startChild(ctx)
		if err == nil {
			s.setChild(nc)
			return nc, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var se *setupError
		if errors.As(err, &se) && se.stage == "directory" {
			return nil, err
		}
		if errors.As(err, &se) && se.reason == BlockedAuth {
			s.setState(StateBlocked, BlockedAuth)
			return nil, ErrBlockedAuth
		}
		stage := "start"
		if se != nil {
			stage = se.stage
		}
		s.emit(Event{Kind: EventError, Detail: "harness " + stage + " failed"})
		s.noteFailure(nil)
	}
}

func (s *Supervisor) setChild(c *child) {
	s.mu.Lock()
	s.child = c
	s.mu.Unlock()
}

// ---- turns ----

func (s *Supervisor) beginTurn(p Prompt) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.turn++
	s.promptID = p.ID
	s.turnActive = true
	s.turnEvents = 0
	s.truncated = false
	return s.turn
}

func (s *Supervisor) endTurn() {
	s.mu.Lock()
	s.turnActive = false
	s.mu.Unlock()
}

// runTurn sends one prompt and waits for it to end. A stop request (ctx) or the
// turn timeout sends session/cancel and waits StopGrace for the agent to answer
// it; an agent that does not is marked unusable and replaced by the caller.
func (s *Supervisor) runTurn(ctx context.Context, c *child, p Prompt) TurnResult {
	s.beginTurn(p)
	defer s.endTurn()
	s.setState(StateBusy, "")
	s.emit(Event{Kind: EventTurnStart})

	callCtx, cancelCall := context.WithCancel(context.Background())
	defer cancelCall()
	var res acpclient.PromptResult
	errCh := make(chan error, 1)
	sid := c.session()
	go func() {
		errCh <- c.client.Call(callCtx, "session/prompt", acpclient.PromptParams{
			SessionID: sid, Prompt: []acpclient.ContentBlock{{Type: "text", Text: p.Text}},
		}, &res)
	}()

	timeout := time.NewTimer(s.cfg.TurnTimeout)
	defer timeout.Stop()
	var graceC <-chan time.Time
	stopCh := ctx.Done()
	stopped, timedOut := false, false
	// The cancel is sent from its own goroutine and the grace timer starts first:
	// a child that has stopped draining its stdin leaves the prompt write (and so
	// the write lock) blocked, and nothing here may wait on that.
	cancelTurn := func() {
		g := time.NewTimer(s.cfg.StopGrace)
		graceC = g.C
		go func() { _ = c.client.Notify("session/cancel", acpclient.CancelParams{SessionID: sid}) }()
	}
	var err error
loop:
	for {
		select {
		case err = <-errCh:
			break loop
		case <-stopCh:
			stopCh, stopped = nil, true
			s.emit(Event{Kind: EventStopping})
			if graceC == nil {
				cancelTurn()
			}
		case <-timeout.C:
			timedOut = true
			if graceC == nil {
				cancelTurn()
			}
		case <-graceC:
			// The agent ignored the cancel: abandon the call and the child.
			c.markUnusable()
			cancelCall()
			// Ending the child closes its pipes, which also frees a write that
			// was blocked on a child that stopped reading.
			s.stopChild(c)
			err = <-errCh
			break loop
		}
	}
	return s.finishTurn(c, p, res, err, stopped, timedOut)
}

func (s *Supervisor) finishTurn(c *child, p Prompt, res acpclient.PromptResult, err error, stopped, timedOut bool) TurnResult {
	var out TurnResult
	var re *acpclient.RPCError
	switch {
	case err == nil:
		out.StopReason = truncateText(res.StopReason, 64)
		if r := s.classify(Failure{Stage: "prompt", StopReason: out.StopReason}); r != "" {
			out.Outcome, out.Reason = TurnBlocked, r
		} else if res.StopReason == "cancelled" || stopped {
			out.Outcome = TurnCancelled
		} else if timedOut {
			out.Outcome = TurnFailed
		} else {
			out.Outcome = TurnCompleted
		}
	case errors.As(err, &re):
		if r := s.classify(Failure{Stage: "prompt", Err: re}); r != "" {
			out.Outcome, out.Reason = TurnBlocked, r
		} else {
			out.Outcome = TurnFailed
			s.emit(Event{Kind: EventError, Detail: fmt.Sprintf("agent error %d", re.Code)})
		}
	case errors.Is(err, acpclient.ErrClosed):
		out.Outcome = TurnChildCrashed
	default: // the call was abandoned
		out.Outcome = TurnFailed
		if stopped {
			out.Outcome = TurnCancelled
		}
	}
	if timedOut && out.Outcome != TurnBlocked {
		s.emit(Event{Kind: EventError, Detail: "turn_timeout"})
		if out.Outcome == TurnCancelled {
			out.Outcome = TurnFailed
		}
	}
	s.emit(Event{Kind: EventTurnEnd, StopReason: out.StopReason, Detail: string(out.Outcome)})
	return out
}

// afterTurn does the child bookkeeping a finished turn calls for.
func (s *Supervisor) afterTurn(c *child, r TurnResult) {
	unusable := c.isUnusable()
	switch {
	case r.Outcome == TurnChildCrashed:
		select {
		case <-c.proc.Done():
		case <-time.After(s.cfg.StopGrace):
		}
		x := ExitInfo{Code: -1}
		select {
		case <-c.proc.Done():
			x = c.proc.Exit()
		default:
		}
		s.emit(Event{Kind: EventChildExit, Detail: exitDetail(x)})
		s.stopChild(c)
		s.setChild(nil)
		s.noteFailure(c)
	case unusable:
		s.stopChild(c)
		s.setChild(nil)
		s.noteFailure(c)
	case r.Outcome == TurnCompleted || r.Outcome == TurnCancelled:
		s.resetFailures()
	}
}

// ---- run loop ----

// Run serves the work source until it ends (io.EOF), the context is cancelled
// (a clean stop, nil error), or the harness cannot be kept running. The
// harness is not started until there is a prompt and is stopped on return.
func (s *Supervisor) Run(ctx context.Context) error {
	defer s.dir.Close()
	defer func() {
		s.mu.Lock()
		c := s.child
		s.child = nil
		s.mu.Unlock()
		s.stopChild(c)
	}()
	s.setState(StateIdle, "")
	for {
		p, err := s.cfg.Work.Next(ctx)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("work source: %w", err)
		}
		if !validPrompt(p) {
			s.emit(Event{Kind: EventError, PromptID: p.ID, Detail: "prompt is empty, too large or not UTF-8"})
			s.cfg.Work.Done(p, TurnResult{Outcome: TurnInvalid})
			continue
		}
		c, err := s.ensureChild(ctx)
		if err != nil {
			switch {
			case ctx.Err() != nil:
				s.cfg.Work.Done(p, TurnResult{Outcome: TurnNotStarted})
				return nil
			case errors.Is(err, ErrDirChanged):
				s.emit(Event{Kind: EventError, Detail: "working directory changed since it was checked"})
				s.cfg.Work.Done(p, TurnResult{Outcome: TurnNotStarted})
			case errors.Is(err, ErrBlockedAuth):
				s.cfg.Work.Done(p, TurnResult{Outcome: TurnBlocked, Reason: BlockedAuth})
			default:
				s.cfg.Work.Done(p, TurnResult{Outcome: TurnBlocked, Reason: BlockedCrashLoop})
			}
			return err
		}
		res := s.runTurn(ctx, c, p)
		s.afterTurn(c, res)
		s.cfg.Work.Done(p, res)
		if res.Outcome == TurnBlocked {
			s.setState(StateBlocked, res.Reason)
			if res.Reason == BlockedAuth {
				return ErrBlockedAuth
			}
			if err := s.cfg.Sleep(ctx, s.cfg.QuotaCooldown); err != nil {
				return nil
			}
		}
		if ctx.Err() != nil {
			return nil
		}
		s.setState(StateIdle, "")
	}
}
