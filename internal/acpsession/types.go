package acpsession

import (
	"context"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/aceteam-ai/citadel-cli/internal/acpclient"
)

// MaxPromptBytes caps one prompt.
const MaxPromptBytes = 64 << 10

// Prompt is one unit of work: the text of one turn. ID is opaque to the
// supervisor and only handed back through WorkSource.Done.
type Prompt struct {
	ID   string
	Text string
}

// TurnOutcome is how a turn ended, from a closed set.
type TurnOutcome string

// Turn outcomes.
const (
	TurnCompleted    TurnOutcome = "completed"
	TurnCancelled    TurnOutcome = "cancelled"
	TurnFailed       TurnOutcome = "failed"
	TurnChildCrashed TurnOutcome = "child_crashed"
	TurnBlocked      TurnOutcome = "blocked"
	TurnInvalid      TurnOutcome = "invalid_prompt"
	TurnNotStarted   TurnOutcome = "not_started"
)

// TurnResult is what Done is told.
type TurnResult struct {
	Outcome    TurnOutcome
	StopReason string
	// Reason is the block reason when Outcome is TurnBlocked.
	Reason string
}

// WorkSource is where prompts come from. Next blocks until a prompt is
// available, the context ends (return its error) or there will be no more work
// (return io.EOF, which stops the supervisor cleanly). A prompt is handed out
// at most once and is never re-sent after a crash: Done reports what became of
// it and the source decides about any retry.
type WorkSource interface {
	Next(ctx context.Context) (Prompt, error)
	Done(p Prompt, r TurnResult)
}

// LaneStateKind is the lane's coarse state.
type LaneStateKind string

// Lane states.
const (
	StateBusy    LaneStateKind = "busy"
	StateIdle    LaneStateKind = "idle"
	StateBlocked LaneStateKind = "blocked"
)

// Block reasons. A BlockClassifier may only return the first two.
const (
	BlockedQuota     = "quota_exhausted"
	BlockedAuth      = "auth_required"
	BlockedCrashLoop = "crash_loop"
)

// LaneState is a state change. Reason is set for StateBlocked only.
type LaneState struct {
	Kind   LaneStateKind
	Reason string
}

// EventKind is the closed set of events the supervisor reports.
type EventKind string

// Event kinds.
const (
	EventTurnStart   EventKind = "turn_start"
	EventTurnEnd     EventKind = "turn_end"
	EventMessage     EventKind = "message"
	EventThought     EventKind = "thought"
	EventToolCall    EventKind = "tool_call"
	EventToolUpdate  EventKind = "tool_update"
	EventPlan        EventKind = "plan"
	EventPermission  EventKind = "permission"
	EventOther       EventKind = "other"
	EventRefused     EventKind = "refused"
	EventError       EventKind = "error"
	EventTruncated   EventKind = "truncated"
	EventChildStart  EventKind = "child_started"
	EventChildExit   EventKind = "child_exited"
	EventBackoff     EventKind = "restart_backoff"
	EventStopping    EventKind = "stopping"
	EventSessionOpen EventKind = "session_open"
)

// Event is one mapped report. Text fields are bounded copies.
type Event struct {
	Kind       EventKind
	Turn       int
	PromptID   string
	Text       string
	ToolCallID string
	ToolKind   string
	Status     string
	StopReason string
	Detail     string
}

// EventSink receives events and state changes. Calls are serialized by the
// supervisor. A slow sink applies backpressure to the harness's output; there
// is no internal queue to grow.
type EventSink interface {
	Event(Event)
	State(LaneState)
}

// Failure describes how a session/new or session/prompt call ended, for a
// BlockClassifier.
type Failure struct {
	Stage      string // "session_new" or "prompt"
	StopReason string
	Err        *acpclient.RPCError
}

// BlockClassifier decides whether a failure means the lane is blocked, and why.
// It returns "", BlockedQuota or BlockedAuth. Anything else is treated as "".
//
// ACP defines no quota or usage signal, and the registry's throttle and auth
// signals for the only ACP entry are still unobserved (VERIFY), so no default
// classifier guesses one: the default never blocks. When a real signal is
// observed, it is added here as a code-table classifier next to the registry
// signal, not as data.
type BlockClassifier func(Failure) string

// ErrNotSeat is returned for an entry that does not authenticate with its own
// seat: this supervisor never renders gateway bindings.
var ErrNotSeat = errors.New("the ACP supervisor serves seat-authenticated harnesses only")

// ErrCrashLoop is returned by Run when the child keeps failing to start or
// initialize.
var ErrCrashLoop = errors.New("harness failed repeatedly; giving up")

// ErrBlockedAuth is returned by Run when the harness reports it is signed out.
var ErrBlockedAuth = errors.New("harness requires sign-in")

func validPrompt(p Prompt) bool {
	return p.Text != "" && len(p.Text) <= MaxPromptBytes && utf8.ValidString(p.Text) && !strings.ContainsRune(p.Text, 0)
}

// StaticWork yields a fixed list of prompts and then io.EOF.
type StaticWork struct {
	prompts []Prompt
	results []TurnResult
}

// NewStaticWork returns a source over the given prompts.
func NewStaticWork(prompts ...Prompt) *StaticWork { return &StaticWork{prompts: prompts} }

// Next implements WorkSource.
func (w *StaticWork) Next(ctx context.Context) (Prompt, error) {
	if err := ctx.Err(); err != nil {
		return Prompt{}, err
	}
	if len(w.prompts) == 0 {
		return Prompt{}, io.EOF
	}
	p := w.prompts[0]
	w.prompts = w.prompts[1:]
	return p, nil
}

// Done implements WorkSource.
func (w *StaticWork) Done(_ Prompt, r TurnResult) { w.results = append(w.results, r) }

// Results returns the outcomes recorded so far.
func (w *StaticWork) Results() []TurnResult { return append([]TurnResult(nil), w.results...) }
