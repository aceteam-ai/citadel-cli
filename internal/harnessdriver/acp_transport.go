package harnessdriver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/aceteam-ai/citadel-cli/internal/acpclient"
)

// ACPProtocolVersion is the Agent Client Protocol version this transport
// negotiates in initialize. An agent answering with another version is refused.
const ACPProtocolVersion = 1

var (
	ErrACPState       = errors.New("harness_acp_state_invalid")
	ErrACPUnsupported = errors.New("harness_acp_command_unsupported")
	ErrACPProtocol    = errors.New("harness_acp_protocol_invalid")
	ErrACPDecision    = errors.New("harness_acp_decision_not_offered")
	// ErrACPSteerUnsupported refuses turn.steer: ACP cannot add input to a
	// running prompt. session.started reports steer false, so the caller queues
	// the text as the next turn.
	ErrACPSteerUnsupported = errors.New("harness_acp_steer_unsupported")
)

const (
	maxACPPending = 16
	maxACPTools   = 1024
	// maxACPQuestionText bounds a question prompt in bytes, inside the schema's
	// 32768 character limit.
	maxACPQuestionText = 8192
)

var acpID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)
var acpCurrency = regexp.MustCompile(`^[A-Z]{3}$`)

// ACPConfig is supplied correlation and delivery for one harness incarnation.
// It establishes no identity, launch permission or isolation.
type ACPConfig struct {
	SessionName string
	Incarnation string
	// Emit delivers each event in order. It is called with the transport's
	// state lock held, so it must not call back into the transport, and the
	// consumer must drain events independently of submitting commands.
	Emit func(context.Context, Event) error
	// Abort, when set, closes the agent's stdin so a stuck write is released.
	Abort func()
	// Now defaults to time.Now.
	Now func() time.Time
	// ClientVersion is reported in initialize clientInfo.
	ClientVersion string
}

// ACPTransport drives one agent that speaks the Agent Client Protocol over
// stdio (newline-delimited JSON-RPC) and projects it onto harness-driver/1.
// The caller owns the process and both pipes; the control plane only sees the
// projected envelopes. The client advertises no fs or terminal capability, so
// the agent uses its own tools in its own workspace and every action reaches
// the caller as a permission request. A permission answer only ever selects a
// one-time allow or reject option, never a persistent grant.
type ACPTransport struct {
	cfg    ACPConfig
	client *acpclient.Client
	ctx    context.Context
	wg     sync.WaitGroup

	// mu guards all state below and serializes sequence allocation and Emit.
	mu          sync.Mutex
	seq         uint64
	starting    bool
	sessionID   string
	loadSession bool
	turn        *acpTurn
	nextID      uint64
}

type acpTurn struct {
	id                  string
	guard               *TurnCompletion
	cancelled           bool
	toolErrors, denials uint64
	approvals           map[string]*acpApproval
	questions           map[string]*acpQuestion
	tools               map[string]*acpTool
}

type acpApproval struct {
	ch            chan string
	choices       []string
	allow, reject string
}

type acpQuestion struct {
	ch       chan Answer
	options  []string
	freeText bool
}

type acpTool struct {
	id       string
	terminal bool
}

func (*ACPTransport) String() string   { return "acp harness transport (redacted)" }
func (*ACPTransport) GoString() string { return "acp harness transport (redacted)" }

// NewACPTransport binds a transport to the agent's stdout (r) and stdin (w).
// Nothing is read until Open.
func NewACPTransport(r io.Reader, w io.Writer, cfg ACPConfig) (*ACPTransport, error) {
	if r == nil || w == nil || cfg.Emit == nil || !acpID.MatchString(cfg.SessionName) || !acpID.MatchString(cfg.Incarnation) {
		return nil, ErrACPState
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	t := &ACPTransport{cfg: cfg}
	t.client = acpclient.New(r, w, acpclient.Options{Handler: acpHandler{t}, Abort: cfg.Abort})
	return t, nil
}

// Open starts reading the agent's output. ctx bounds the transport's lifetime.
func (t *ACPTransport) Open(ctx context.Context) {
	t.ctx = ctx
	t.client.Start(ctx)
}

// Done is closed when the agent's output stream has ended.
func (t *ACPTransport) Done() <-chan struct{} { return t.client.Done() }

// Wait returns once every submitted turn has emitted its completion (or failed
// to deliver it because the context ended).
func (t *ACPTransport) Wait() { t.wg.Wait() }

// Handle applies one harness-driver/1 command. session.start runs initialize
// and session/new (or session/load) before returning; turn.submit returns once
// the prompt is accepted for sending and its events, ending with exactly one
// turn.completed, are emitted as they arrive.
func (t *ACPTransport) Handle(ctx context.Context, c Command) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if c.SessionName != t.cfg.SessionName || c.Incarnation != t.cfg.Incarnation || t.ctx == nil {
		return ErrACPState
	}
	switch c.Type {
	case "session.start":
		var s Start
		if json.Unmarshal(c.Data, &s) != nil {
			return ErrProtocol
		}
		return t.start(ctx, s)
	case "turn.submit":
		var s Text
		if json.Unmarshal(c.Data, &s) != nil {
			return ErrProtocol
		}
		turnID := c.TurnID
		if turnID == "" {
			turnID = c.RequestID
		}
		return t.submit(turnID, s.Text)
	case "turn.interrupt":
		return t.interrupt(ctx, c.TurnID)
	case "approval.respond":
		var r Respond
		if json.Unmarshal(c.Data, &r) != nil {
			return ErrProtocol
		}
		return t.respond(ctx, r)
	case "question.respond":
		var a Answer
		if json.Unmarshal(c.Data, &a) != nil {
			return ErrProtocol
		}
		return t.answer(a)
	case "turn.steer":
		return ErrACPSteerUnsupported
	default:
		return ErrACPUnsupported
	}
}

type acpInitParams struct {
	ProtocolVersion int `json:"protocolVersion"`
	// Always an empty object: no fs and no terminal capability in v1.
	ClientCapabilities struct{}       `json:"clientCapabilities"`
	ClientInfo         acpclient.Info `json:"clientInfo"`
}

type acpInitResult struct {
	ProtocolVersion   int `json:"protocolVersion"`
	AgentCapabilities struct {
		LoadSession bool `json:"loadSession"`
	} `json:"agentCapabilities"`
}

type acpLoadParams struct {
	SessionID  string            `json:"sessionId"`
	Cwd        string            `json:"cwd"`
	McpServers []json.RawMessage `json:"mcpServers"`
}

func (t *ACPTransport) start(ctx context.Context, s Start) error {
	if !filepath.IsAbs(s.Workspace) {
		return ErrACPState
	}
	t.mu.Lock()
	if t.starting {
		t.mu.Unlock()
		return ErrACPState
	}
	t.starting = true
	t.mu.Unlock()

	version := t.cfg.ClientVersion
	if version == "" {
		version = "0"
	}
	var init acpInitResult
	if err := t.client.Call(ctx, "initialize", acpInitParams{ProtocolVersion: ACPProtocolVersion, ClientInfo: acpclient.Info{Name: "citadel", Version: version}}, &init); err != nil {
		return ErrACPProtocol
	}
	if init.ProtocolVersion != ACPProtocolVersion {
		return ErrACPProtocol
	}
	load := init.AgentCapabilities.LoadSession
	var sessionID string
	if s.ResumeRef != "" && load {
		// The agent replays history as session/update before answering; no turn
		// is open, so the replay is not projected.
		if err := t.client.Call(ctx, "session/load", acpLoadParams{SessionID: s.ResumeRef, Cwd: s.Workspace, McpServers: []json.RawMessage{}}, nil); err != nil {
			return ErrACPProtocol
		}
		sessionID = s.ResumeRef
	} else {
		var created acpclient.NewSessionResult
		if err := t.client.Call(ctx, "session/new", acpclient.NewSessionParams{Cwd: s.Workspace, McpServers: []json.RawMessage{}}, &created); err != nil {
			return ErrACPProtocol
		}
		sessionID = created.SessionID
	}
	if !acpID.MatchString(sessionID) {
		return ErrACPProtocol
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sessionID, t.loadSession = sessionID, load
	// Steer is never available over ACP. Questions are not advertised because
	// the client offers no elicitation capability, so a question arrives as
	// assistant text that ends the turn and the answer is the next turn.
	return t.emitLocked(ctx, nil, "session.started", "", Started{Capabilities: Capabilities{Resume: load, Steer: false, Questions: false, Usage: true}}, false)
}

func (t *ACPTransport) submit(turnID, text string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.sessionID == "" || t.turn != nil {
		return ErrACPState
	}
	guard, err := NewTurnCompletion(TurnEnvelope{SessionName: t.cfg.SessionName, Incarnation: t.cfg.Incarnation, NativeID: t.sessionID, TurnID: turnID})
	if err != nil {
		return ErrACPState
	}
	turn := &acpTurn{id: turnID, guard: guard, approvals: map[string]*acpApproval{}, questions: map[string]*acpQuestion{}, tools: map[string]*acpTool{}}
	t.turn = turn
	sessionID := t.sessionID
	t.wg.Add(1)
	go t.prompt(turn, sessionID, text)
	return nil
}

type acpPromptResult struct {
	StopReason string `json:"stopReason"`
	Usage      *struct {
		InputTokens      json.RawMessage `json:"inputTokens"`
		OutputTokens     json.RawMessage `json:"outputTokens"`
		CachedReadTokens json.RawMessage `json:"cachedReadTokens"`
	} `json:"usage"`
}

// prompt owns the turn's single completion. Every exit path emits exactly one
// turn.completed: the agent's stop reason, an error answer, or, when the
// stream ends first, the driver's unknown completion.
func (t *ACPTransport) prompt(turn *acpTurn, sessionID, text string) {
	defer t.wg.Done()
	var result acpPromptResult
	err := t.client.Call(t.ctx, "session/prompt", acpclient.PromptParams{SessionID: sessionID, Prompt: []acpclient.ContentBlock{{Type: "text", Text: text}}}, &result)

	t.mu.Lock()
	defer t.mu.Unlock()
	// The agent is done with this prompt; anything still pending is cancelled.
	t.cancelPendingLocked(t.ctx, turn)
	t.turn = nil
	var rpcErr *acpclient.RPCError
	switch {
	case err == nil:
		if result.Usage != nil {
			u := Usage{InputTokens: acpCount(result.Usage.InputTokens), OutputTokens: acpCount(result.Usage.OutputTokens), CachedTokens: acpCount(result.Usage.CachedReadTokens)}
			if u.InputTokens != nil || u.OutputTokens != nil || u.CachedTokens != nil {
				_ = t.emitLocked(t.ctx, turn, "usage.reported", turn.id, u, false)
			}
		}
		outcome, reason := acpStopOutcome(result.StopReason)
		_ = t.emitLocked(t.ctx, turn, "turn.completed", turn.id, Completed{Outcome: outcome, ToolErrors: turn.toolErrors, Denials: turn.denials, CountsScope: "observed_items", Reason: reason}, false)
	case errors.As(err, &rpcErr):
		outcome := "failed"
		if turn.cancelled {
			outcome = "interrupted"
		}
		_ = t.emitLocked(t.ctx, turn, "turn.completed", turn.id, Completed{Outcome: outcome, ToolErrors: turn.toolErrors, Denials: turn.denials, CountsScope: "observed_items"}, false)
	default:
		// The process died or the stream ended mid-turn: one unknown completion.
		e, ferr := turn.guard.Finish(t.cfg.Now().UTC())
		if ferr != nil || e.Type == "" || t.seq >= maxProjectionSeq {
			return
		}
		t.seq++
		e.Seq = t.seq
		if e.Validate() == nil {
			_ = t.cfg.Emit(t.ctx, e)
		}
	}
}

// acpStopOutcome maps an ACP stop reason. An unrecognized reason is never
// reported as success.
func acpStopOutcome(reason string) (string, string) {
	switch reason {
	case "end_turn":
		return "completed", ""
	case "cancelled":
		return "interrupted", ""
	case "refusal", "max_tokens", "max_turn_requests":
		return "failed", reason
	default:
		return "unknown", ""
	}
}

func (t *ACPTransport) interrupt(ctx context.Context, turnID string) error {
	t.mu.Lock()
	turn := t.turn
	if turn == nil || (turnID != "" && turnID != turn.id) {
		t.mu.Unlock()
		return ErrACPState
	}
	turn.cancelled = true
	t.cancelPendingLocked(ctx, turn)
	sessionID := t.sessionID
	t.mu.Unlock()
	// The prompt is still answered by the agent, with stop reason cancelled.
	if err := t.client.Notify("session/cancel", acpclient.CancelParams{SessionID: sessionID}); err != nil {
		return ErrWrite
	}
	return nil
}

// cancelPendingLocked answers every open permission request and question with
// cancelled and reports each approval as resolved.
func (t *ACPTransport) cancelPendingLocked(ctx context.Context, turn *acpTurn) {
	for _, id := range sortedKeys(turn.approvals) {
		p := turn.approvals[id]
		delete(turn.approvals, id)
		_ = t.emitLocked(ctx, turn, "approval.resolved", turn.id, Resolution{ID: id, Decision: "cancel"}, true)
		p.ch <- "cancel"
	}
	for id, q := range turn.questions {
		delete(turn.questions, id)
		q.ch <- Answer{}
	}
}

func sortedKeys(m map[string]*acpApproval) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// Approval ids carry an increasing counter; order them numerically.
	sort.Slice(keys, func(i, j int) bool {
		if len(keys[i]) != len(keys[j]) {
			return len(keys[i]) < len(keys[j])
		}
		return keys[i] < keys[j]
	})
	return keys
}

func (t *ACPTransport) respond(ctx context.Context, r Respond) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.turn == nil {
		return ErrACPState
	}
	p, ok := t.turn.approvals[r.ApprovalID]
	if !ok {
		return ErrACPState
	}
	offered := false
	for _, c := range p.choices {
		offered = offered || c == r.Decision
	}
	if !offered {
		return ErrACPDecision
	}
	delete(t.turn.approvals, r.ApprovalID)
	if r.Decision == "decline" {
		t.turn.denials++
	}
	_ = t.emitLocked(ctx, t.turn, "approval.resolved", t.turn.id, Resolution{ID: r.ApprovalID, Decision: r.Decision}, false)
	p.ch <- r.Decision
	return nil
}

func (t *ACPTransport) answer(a Answer) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.turn == nil {
		return ErrACPState
	}
	q, ok := t.turn.questions[a.QuestionID]
	if !ok {
		return ErrACPState
	}
	if a.Option != "" {
		found := false
		for _, o := range q.options {
			found = found || o == a.Option
		}
		if !found {
			return ErrACPDecision
		}
	} else if !q.freeText {
		return ErrACPDecision
	}
	delete(t.turn.questions, a.QuestionID)
	q.ch <- a
	return nil
}

// emitLocked allocates the next sequence and delivers one event. turn, when
// set, routes the event through the turn's completion guard. Callers hold mu.
func (t *ACPTransport) emitLocked(ctx context.Context, turn *acpTurn, kind, turnID string, payload any, derived bool) error {
	if t.seq >= maxProjectionSeq {
		return ErrACPState
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return ErrACPProtocol
	}
	e := Event{Protocol: Version, Type: kind, SessionName: t.cfg.SessionName, Incarnation: t.cfg.Incarnation, NativeID: t.sessionID, TurnID: turnID, Seq: t.seq + 1, TS: t.cfg.Now().UTC(), Source: "native", Fidelity: "structured", Data: data}
	if derived {
		e.Source, e.Fidelity = "driver", "derived"
	}
	if e.Validate() != nil {
		return ErrACPProtocol
	}
	if turn != nil {
		if err := turn.guard.Forward(e); err != nil {
			return err
		}
	}
	t.seq++
	return t.cfg.Emit(ctx, e)
}

// acpHandler keeps the acpclient.Handler methods off the exported surface.
type acpHandler struct{ t *ACPTransport }

func (h acpHandler) Notification(method string, params json.RawMessage) {
	if method == "session/update" {
		h.t.update(params)
	}
}

func (h acpHandler) Request(ctx context.Context, method string, params json.RawMessage) (any, *acpclient.RPCError) {
	switch method {
	case "session/request_permission":
		return h.t.permission(ctx, params), nil
	case "elicitation/create":
		return h.t.elicit(ctx, params), nil
	default:
		// fs/* and terminal/* are never advertised, so they are not served.
		return nil, &acpclient.RPCError{Code: acpclient.CodeMethodNotFound, Message: "method not found"}
	}
}

type acpUsageUpdate struct {
	SessionID string `json:"sessionId"`
	Update    struct {
		SessionUpdate string          `json:"sessionUpdate"`
		Used          json.RawMessage `json:"used"`
		Size          json.RawMessage `json:"size"`
		Cost          *struct {
			Amount   json.RawMessage `json:"amount"`
			Currency string          `json:"currency"`
		} `json:"cost"`
	} `json:"update"`
}

func (t *ACPTransport) update(params json.RawMessage) {
	var head acpUsageUpdate
	if json.Unmarshal(params, &head) != nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.sessionID == "" || head.SessionID != t.sessionID {
		return
	}
	turn := t.turn
	if head.Update.SessionUpdate == "usage_update" {
		u := Usage{ContextTokens: acpCount(head.Update.Used), ContextWindow: acpCount(head.Update.Size)}
		if c := head.Update.Cost; c != nil && acpCurrency.MatchString(c.Currency) {
			if amount, err := strconv.ParseFloat(string(bytes.TrimSpace(c.Amount)), 64); err == nil && amount >= 0 && amount <= 1e9 && !math.IsNaN(amount) {
				u.Cost = &Cost{Amount: amount, Currency: c.Currency}
			}
		}
		if u.ContextTokens == nil && u.ContextWindow == nil && u.Cost == nil {
			return
		}
		turnID := ""
		if turn != nil {
			turnID = turn.id
		}
		_ = t.emitLocked(t.ctx, turn, "usage.reported", turnID, u, false)
		return
	}
	// Outside a turn (including a session/load history replay) nothing else is
	// projected.
	if turn == nil {
		return
	}
	u, err := acpclient.ParseUpdate(params)
	if err != nil {
		return
	}
	switch u.Kind {
	case acpclient.KindMessage:
		if u.Text != "" {
			_ = t.emitLocked(t.ctx, turn, "assistant.delta", turn.id, Text{Text: u.Text}, false)
		}
	case acpclient.KindToolCall, acpclient.KindToolDone:
		t.toolLocked(turn, u)
	}
}

func (t *ACPTransport) toolLocked(turn *acpTurn, u acpclient.Update) {
	if u.ToolCallID == "" {
		return
	}
	tool, seen := turn.tools[u.ToolCallID]
	if !seen {
		if len(turn.tools) >= maxACPTools {
			return
		}
		t.nextID++
		tool = &acpTool{id: "tool-" + strconv.FormatUint(t.nextID, 10)}
		turn.tools[u.ToolCallID] = tool
	}
	if tool.terminal {
		return
	}
	switch u.Status {
	case "completed":
		tool.terminal = true
		ok := false
		_ = t.emitLocked(t.ctx, turn, "tool.activity", turn.id, Tool{ID: tool.id, State: "completed", IsError: &ok}, false)
	case "failed":
		tool.terminal = true
		turn.toolErrors++
		failed := true
		_ = t.emitLocked(t.ctx, turn, "tool.activity", turn.id, Tool{ID: tool.id, State: "failed", IsError: &failed}, false)
	default:
		if !seen {
			_ = t.emitLocked(t.ctx, turn, "tool.activity", turn.id, Tool{ID: tool.id, State: "started"}, false)
		}
	}
}

// permission maps session/request_permission onto approval.requested. Only
// the first allow_once and reject_once options are ever kept; allow_always and
// reject_always are dropped, so no answer can create a standing grant inside
// the harness that would bypass later approvals.
func (t *ACPTransport) permission(ctx context.Context, params json.RawMessage) any {
	req, err := acpclient.ParsePermissionRequest(params)
	if err != nil {
		return acpclient.Cancelled()
	}
	t.mu.Lock()
	turn := t.turn
	if turn == nil || turn.cancelled || req.SessionID != t.sessionID || len(turn.approvals) >= maxACPPending {
		t.mu.Unlock()
		return acpclient.Cancelled()
	}
	p := &acpApproval{ch: make(chan string, 1)}
	for _, o := range req.Options {
		switch {
		case o.Kind == acpclient.OptionAllowOnce && p.allow == "":
			p.allow = o.OptionID
		case o.Kind == acpclient.OptionRejectOnce && p.reject == "":
			p.reject = o.OptionID
		}
	}
	if p.allow != "" {
		p.choices = append(p.choices, "accept")
	}
	if p.reject != "" {
		p.choices = append(p.choices, "decline")
	}
	p.choices = append(p.choices, "cancel")
	t.nextID++
	id := "approval-" + strconv.FormatUint(t.nextID, 10)
	if t.emitLocked(ctx, turn, "approval.requested", turn.id, Approval{ID: id, Kind: acpApprovalKind(req.ToolCall.Kind), Choices: p.choices}, false) != nil {
		t.mu.Unlock()
		return acpclient.Cancelled()
	}
	turn.approvals[id] = p
	t.mu.Unlock()

	var decision string
	select {
	case decision = <-p.ch:
	case <-ctx.Done():
		decision = "cancel"
	}
	switch decision {
	case "accept":
		return acpclient.Selected(p.allow)
	case "decline":
		return acpclient.Selected(p.reject)
	default:
		return acpclient.Cancelled()
	}
}

func acpApprovalKind(kind string) string {
	switch kind {
	case "execute":
		return "command"
	case "edit", "delete", "move":
		return "file_change"
	default:
		return "other"
	}
}

type acpElicitation struct {
	Message         string `json:"message"`
	RequestedSchema struct {
		Type       string `json:"type"`
		Properties map[string]struct {
			Type string   `json:"type"`
			Enum []string `json:"enum"`
		} `json:"properties"`
	} `json:"requestedSchema"`
}

type acpElicitResult struct {
	Action  string            `json:"action"`
	Content map[string]string `json:"content,omitempty"`
}

// elicit maps elicitation/create onto question.requested where the form is
// one string field, free text or a short closed list. Anything else is
// declined. The client does not advertise elicitation in v1, so a conforming
// agent asks its questions as assistant text instead.
func (t *ACPTransport) elicit(ctx context.Context, params json.RawMessage) any {
	var req acpElicitation
	if json.Unmarshal(params, &req) != nil || req.RequestedSchema.Type != "object" || len(req.RequestedSchema.Properties) != 1 {
		return acpElicitResult{Action: "decline"}
	}
	var field string
	var options []string
	for name, p := range req.RequestedSchema.Properties {
		if p.Type != "string" || len(p.Enum) > 8 {
			return acpElicitResult{Action: "decline"}
		}
		field = name
		seen := map[string]bool{}
		for _, o := range p.Enum {
			if o == "" || len(o) > 256 || !utf8.ValidString(o) || seen[o] {
				return acpElicitResult{Action: "decline"}
			}
			seen[o] = true
			options = append(options, o)
		}
	}
	prompt := req.Message
	if len(prompt) > maxACPQuestionText {
		prompt = prompt[:maxACPQuestionText]
		for !utf8.ValidString(prompt) {
			prompt = prompt[:len(prompt)-1]
		}
	}
	if prompt == "" || !utf8.ValidString(prompt) {
		return acpElicitResult{Action: "decline"}
	}
	if options == nil {
		options = []string{}
	}
	t.mu.Lock()
	turn := t.turn
	if turn == nil || turn.cancelled || len(turn.questions) >= maxACPPending {
		t.mu.Unlock()
		return acpElicitResult{Action: "cancel"}
	}
	q := &acpQuestion{ch: make(chan Answer, 1), options: options, freeText: len(options) == 0}
	t.nextID++
	id := "question-" + strconv.FormatUint(t.nextID, 10)
	if t.emitLocked(ctx, turn, "question.requested", turn.id, Question{ID: id, Prompt: prompt, Options: options, AllowFreeText: q.freeText}, false) != nil {
		t.mu.Unlock()
		return acpElicitResult{Action: "decline"}
	}
	turn.questions[id] = q
	t.mu.Unlock()
	var a Answer
	select {
	case a = <-q.ch:
	case <-ctx.Done():
	}
	value := a.Option
	if value == "" {
		value = a.Text
	}
	if value == "" {
		return acpElicitResult{Action: "cancel"}
	}
	return acpElicitResult{Action: "accept", Content: map[string]string{field: value}}
}

// acpCount reads a non-negative JSON integer no larger than 2^53-1; anything
// else is unknown (nil), never zero.
func acpCount(raw json.RawMessage) *uint64 {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil
	}
	n, err := strconv.ParseUint(string(raw), 10, 64)
	if err != nil || n > maxProjectionSeq {
		return nil
	}
	return &n
}
