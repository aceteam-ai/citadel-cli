package harnessdriver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

var updateACPGolden = flag.Bool("update-acp-golden", false, "rewrite testdata/acp-prompt-events.ndjson")

type acpHarness struct {
	t      *testing.T
	tr     *ACPTransport
	agent  *fakeACPAgent
	events chan Event
	cancel context.CancelFunc
}

func newACPHarness(t *testing.T, configure func(*fakeACPAgent)) *acpHarness {
	t.Helper()
	agentOutR, agentOutW := io.Pipe() // agent stdout -> transport
	clientOutR, clientOutW := io.Pipe()
	agent := newFakeACPAgent(t, clientOutR, agentOutW)
	if configure != nil {
		configure(agent)
	}
	events := make(chan Event, 256)
	tr, err := NewACPTransport(agentOutR, clientOutW, ACPConfig{
		SessionName: "synthetic", Incarnation: "generation-1",
		Emit: func(ctx context.Context, e Event) error {
			select {
			case events <- e:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
		Abort: func() { _ = clientOutW.Close() },
		Now:   func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go agent.run()
	tr.Open(ctx)
	h := &acpHarness{t: t, tr: tr, agent: agent, events: events, cancel: cancel}
	t.Cleanup(func() {
		_ = agentOutW.Close()
		_ = clientOutW.Close()
		_ = clientOutR.Close()
		tr.Wait()
		cancel()
		<-agent.finished
	})
	return h
}

func acpCommand(kind, turnID, requestID string, data any) Command {
	raw, _ := json.Marshal(data)
	return Command{Protocol: Version, Type: kind, SessionName: "synthetic", Incarnation: "generation-1", NativeID: "", TurnID: turnID, RequestID: requestID, Data: raw}
}

func (h *acpHarness) handle(c Command) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return h.tr.Handle(ctx, c)
}

func (h *acpHarness) start(resumeRef string) Event {
	h.t.Helper()
	if err := h.handle(acpCommand("session.start", "", "request-1", Start{Workspace: "/synthetic/workspace", Model: "synthetic-model", ResumeRef: resumeRef})); err != nil {
		h.t.Fatalf("start: %v", err)
	}
	e := h.next()
	if e.Type != "session.started" {
		h.t.Fatalf("first event %s", e.Type)
	}
	return e
}

func (h *acpHarness) submit(turnID string) {
	h.t.Helper()
	if err := h.handle(acpCommand("turn.submit", turnID, "request-2", Text{Text: "A synthetic prompt."})); err != nil {
		h.t.Fatalf("submit: %v", err)
	}
}

func (h *acpHarness) next() Event {
	h.t.Helper()
	select {
	case e := <-h.events:
		return e
	case <-time.After(5 * time.Second):
		h.t.Fatal("no event")
		return Event{}
	}
}

// untilCompleted collects events through the turn's completion, then checks
// that nothing else, in particular no second completion, follows.
func (h *acpHarness) untilCompleted() []Event {
	h.t.Helper()
	var out []Event
	for {
		e := h.next()
		out = append(out, e)
		if e.Type == "turn.completed" {
			break
		}
	}
	h.tr.Wait()
	select {
	case e := <-h.events:
		h.t.Fatalf("event after completion: %s", e.Type)
	case <-time.After(50 * time.Millisecond):
	}
	return out
}

func completedOf(t *testing.T, e Event) Completed {
	t.Helper()
	if e.Type != "turn.completed" {
		t.Fatalf("not a completion: %s", e.Type)
	}
	var c Completed
	if err := json.Unmarshal(e.Data, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestACPProtocolVersionPinned(t *testing.T) {
	if ACPProtocolVersion != 1 {
		t.Fatalf("ACP protocol version changed to %d; update docs/harness-driver-protocol.md", ACPProtocolVersion)
	}
	doc, err := os.ReadFile("../../docs/harness-driver-protocol.md")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(doc, []byte("ACP protocol version 1")) {
		t.Fatal("docs do not pin the ACP protocol version")
	}
}

func TestACPPromptCompletesExactlyOnce(t *testing.T) {
	h := newACPHarness(t, func(a *fakeACPAgent) {
		a.onPrompt = func(a *fakeACPAgent, text string) any {
			if text != "A synthetic prompt." {
				a.t.Errorf("prompt text %q", text)
			}
			a.update(map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "hidden"}})
			a.update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "A synthetic reply."}})
			a.update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "native-call", "title": "t", "kind": "execute", "status": "pending"})
			a.update(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "native-call", "status": "in_progress"})
			a.update(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "native-call", "status": "completed"})
			a.update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "native-call-2", "title": "t", "kind": "read", "status": "failed"})
			a.update(map[string]any{"sessionUpdate": "usage_update", "used": 5300, "size": 200000, "cost": map[string]any{"amount": 0.05, "currency": "USD"}})
			a.update(map[string]any{"sessionUpdate": "plan", "entries": []any{}})
			return map[string]any{"stopReason": "end_turn", "usage": map[string]any{"inputTokens": 120, "outputTokens": 40, "totalTokens": 160, "cachedReadTokens": 100}}
		}
	})
	started := h.start("")
	h.submit("turn-1")
	events := append([]Event{started}, h.untilCompleted()...)

	var lines []byte
	for _, e := range events {
		if err := e.Validate(); err != nil {
			t.Fatalf("%s: %v", e.Type, err)
		}
		raw, _ := json.Marshal(e)
		lines = append(append(lines, raw...), '\n')
	}
	const golden = "testdata/acp-prompt-events.ndjson"
	if *updateACPGolden {
		if err := os.WriteFile(golden, lines, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(lines, want) {
		t.Fatalf("events differ from %s:\n%s", golden, lines)
	}

	// initialize never advertises fs or terminal.
	init := h.agent.call("initialize")
	if bytes.Contains(init.Params, []byte(`"fs"`)) || bytes.Contains(init.Params, []byte(`"terminal"`)) || !bytes.Contains(init.Params, []byte(`"clientCapabilities":{}`)) {
		t.Fatalf("initialize advertised client capabilities: %s", init.Params)
	}
	if got := strings.Join(h.agent.methods(), ","); got != "initialize,session/new,session/prompt" {
		t.Fatalf("methods %s", got)
	}
}

func TestACPStopReasons(t *testing.T) {
	for _, tc := range []struct{ stop, outcome, reason string }{
		{"end_turn", "completed", ""},
		{"cancelled", "interrupted", ""},
		{"refusal", "failed", "refusal"},
		{"max_tokens", "failed", "max_tokens"},
		{"max_turn_requests", "failed", "max_turn_requests"},
		{"something_new", "unknown", ""},
	} {
		t.Run(tc.stop, func(t *testing.T) {
			h := newACPHarness(t, func(a *fakeACPAgent) {
				a.onPrompt = func(*fakeACPAgent, string) any { return map[string]any{"stopReason": tc.stop} }
			})
			h.start("")
			h.submit("turn-1")
			events := h.untilCompleted()
			if len(events) != 1 {
				t.Fatalf("events %d", len(events))
			}
			c := completedOf(t, events[0])
			if c.Outcome != tc.outcome || c.Reason != tc.reason || events[0].Source != "native" {
				t.Fatalf("got %+v from %s", c, events[0].Source)
			}
		})
	}
}

func TestACPInterruptCancelsPendingPermission(t *testing.T) {
	answers := make(chan json.RawMessage, 1)
	cancels := make(chan fakeACPMessage, 1)
	h := newACPHarness(t, func(a *fakeACPAgent) {
		a.onPrompt = func(a *fakeACPAgent, _ string) any {
			answers <- a.request("session/request_permission", permissionParams(a.sessionID, "execute", [2]string{"allow", "allow_once"}, [2]string{"reject", "reject_once"}))
			cancels <- a.waitNotification()
			return map[string]any{"stopReason": "cancelled"}
		}
	})
	h.start("")
	h.submit("turn-1")
	requested := h.next()
	if requested.Type != "approval.requested" {
		t.Fatalf("got %s", requested.Type)
	}
	if err := h.handle(acpCommand("turn.interrupt", "turn-1", "request-3", Empty{})); err != nil {
		t.Fatal(err)
	}
	if outcome, _ := permissionOutcome(t, <-answers); outcome != "cancelled" {
		t.Fatalf("pending permission answered %s", outcome)
	}
	if note := <-cancels; note.Method != "session/cancel" || !bytes.Contains(note.Params, []byte(`"fake-session-1"`)) {
		t.Fatalf("notification %s %s", note.Method, note.Params)
	}
	events := h.untilCompleted()
	if len(events) != 2 || events[0].Type != "approval.resolved" || !bytes.Contains(events[0].Data, []byte(`"cancel"`)) {
		t.Fatalf("events %+v", events)
	}
	if c := completedOf(t, events[1]); c.Outcome != "interrupted" {
		t.Fatalf("outcome %s", c.Outcome)
	}
	// The cancelled approval can no longer be answered.
	if err := h.handle(acpCommand("approval.respond", "turn-1", "request-4", Respond{ApprovalID: "approval-1", Decision: "accept"})); !errors.Is(err, ErrACPState) {
		t.Fatalf("late answer: %v", err)
	}
}

func TestACPPermissionNeverSelectsPersistentGrant(t *testing.T) {
	answers := make(chan json.RawMessage, 3)
	h := newACPHarness(t, func(a *fakeACPAgent) {
		a.onPrompt = func(a *fakeACPAgent, _ string) any {
			all := [][2]string{{"always-allow", "allow_always"}, {"once-allow", "allow_once"}, {"always-reject", "reject_always"}, {"once-reject", "reject_once"}}
			answers <- a.request("session/request_permission", permissionParams(a.sessionID, "edit", all...))
			answers <- a.request("session/request_permission", permissionParams(a.sessionID, "execute", all...))
			answers <- a.request("session/request_permission", permissionParams(a.sessionID, "fetch", [2]string{"always-allow", "allow_always"}, [2]string{"always-reject", "reject_always"}))
			return map[string]any{"stopReason": "end_turn"}
		}
	})
	h.start("")
	h.submit("turn-1")
	for i, step := range []struct {
		kind, decision, outcome, option string
		choices                         []string
	}{
		{"file_change", "accept", "selected", "once-allow", []string{"accept", "decline", "cancel"}},
		{"command", "decline", "selected", "once-reject", []string{"accept", "decline", "cancel"}},
		{"other", "cancel", "cancelled", "", []string{"cancel"}},
	} {
		e := h.next()
		var a Approval
		if e.Type != "approval.requested" || json.Unmarshal(e.Data, &a) != nil {
			t.Fatalf("step %d: %s", i, e.Type)
		}
		if a.Kind != step.kind || strings.Join(a.Choices, ",") != strings.Join(step.choices, ",") {
			t.Fatalf("step %d: %+v", i, a)
		}
		if step.decision == "cancel" {
			// Only cancel was offered: accepting is refused, so the persistent
			// grant cannot be reached.
			for _, refused := range []string{"accept", "decline"} {
				if err := h.handle(acpCommand("approval.respond", "turn-1", "request-x", Respond{ApprovalID: a.ID, Decision: refused})); !errors.Is(err, ErrACPDecision) {
					t.Fatalf("%s not refused: %v", refused, err)
				}
			}
		}
		if err := h.handle(acpCommand("approval.respond", "turn-1", "request-y", Respond{ApprovalID: a.ID, Decision: step.decision})); err != nil {
			t.Fatal(err)
		}
		outcome, option := permissionOutcome(t, <-answers)
		if outcome != step.outcome || option != step.option || strings.HasPrefix(option, "always") {
			t.Fatalf("step %d answered %s %s", i, outcome, option)
		}
		if r := h.next(); r.Type != "approval.resolved" {
			t.Fatalf("step %d: %s", i, r.Type)
		}
	}
	events := h.untilCompleted()
	if c := completedOf(t, events[len(events)-1]); c.Outcome != "completed" || c.Denials != 1 {
		t.Fatalf("completion %+v", c)
	}
}

func TestACPLoadSessionOnlyWhenAdvertised(t *testing.T) {
	t.Run("advertised", func(t *testing.T) {
		h := newACPHarness(t, func(a *fakeACPAgent) {
			a.loadSession = true
			a.sessionID = "resume-1"
			a.onLoad = func(a *fakeACPAgent) {
				a.update(map[string]any{"sessionUpdate": "user_message_chunk", "content": map[string]any{"type": "text", "text": "old"}})
				a.update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "old reply"}})
			}
		})
		started := h.start("resume-1")
		if !bytes.Contains(started.Data, []byte(`"resume":true`)) || !bytes.Contains(started.Data, []byte(`"steer":false`)) || started.NativeID != "resume-1" {
			t.Fatalf("started %s %s", started.NativeID, started.Data)
		}
		if got := strings.Join(h.agent.methods(), ","); got != "initialize,session/load" {
			t.Fatalf("methods %s", got)
		}
		if load := h.agent.call("session/load"); !bytes.Contains(load.Params, []byte(`"sessionId":"resume-1"`)) || !bytes.Contains(load.Params, []byte(`"mcpServers":[]`)) {
			t.Fatalf("load params %s", load.Params)
		}
		select {
		case e := <-h.events:
			t.Fatalf("history replay projected: %s", e.Type)
		case <-time.After(50 * time.Millisecond):
		}
	})
	t.Run("not advertised", func(t *testing.T) {
		h := newACPHarness(t, nil)
		started := h.start("resume-1")
		if !bytes.Contains(started.Data, []byte(`"resume":false`)) || started.NativeID != "fake-session-1" {
			t.Fatalf("started %s %s", started.NativeID, started.Data)
		}
		if got := strings.Join(h.agent.methods(), ","); got != "initialize,session/new" {
			t.Fatalf("methods %s", got)
		}
	})
}

func TestACPProcessDeathMidTurnIsUnknown(t *testing.T) {
	h := newACPHarness(t, func(a *fakeACPAgent) {
		a.onPrompt = func(a *fakeACPAgent, _ string) any {
			a.update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "c", "status": "failed"})
			a.die()
			return nil
		}
	})
	h.start("")
	h.submit("turn-1")
	events := h.untilCompleted()
	if len(events) != 2 || events[0].Type != "tool.activity" {
		t.Fatalf("events %+v", events)
	}
	last := events[1]
	c := completedOf(t, last)
	if c.Outcome != "unknown" || c.ToolErrors != 1 || last.Source != "driver" || last.Seq != events[0].Seq+1 {
		t.Fatalf("completion %+v %s seq %d", c, last.Source, last.Seq)
	}
}

func TestACPRefusals(t *testing.T) {
	t.Run("steer", func(t *testing.T) {
		h := newACPHarness(t, func(a *fakeACPAgent) {
			a.onPrompt = func(a *fakeACPAgent, _ string) any {
				a.waitNotification()
				return map[string]any{"stopReason": "cancelled"}
			}
		})
		h.start("")
		h.submit("turn-1")
		if err := h.handle(acpCommand("turn.steer", "turn-1", "request-3", Steer{Text: "more"})); !errors.Is(err, ErrACPSteerUnsupported) {
			t.Fatalf("steer: %v", err)
		}
		if err := h.handle(acpCommand("turn.submit", "turn-2", "request-4", Text{Text: "x"})); !errors.Is(err, ErrACPState) {
			t.Fatalf("overlapping turn: %v", err)
		}
		if err := h.handle(acpCommand("turn.interrupt", "turn-1", "request-5", Empty{})); err != nil {
			t.Fatal(err)
		}
		if c := completedOf(t, h.untilCompleted()[0]); c.Outcome != "interrupted" {
			t.Fatalf("outcome %s", c.Outcome)
		}
	})
	t.Run("protocol version", func(t *testing.T) {
		h := newACPHarness(t, func(a *fakeACPAgent) { a.version = 2 })
		err := h.handle(acpCommand("session.start", "", "request-1", Start{Workspace: "/synthetic/workspace", Model: "synthetic-model"}))
		if !errors.Is(err, ErrACPProtocol) {
			t.Fatalf("version: %v", err)
		}
	})
	t.Run("client methods", func(t *testing.T) {
		answers := make(chan json.RawMessage, 2)
		h := newACPHarness(t, func(a *fakeACPAgent) {
			a.onPrompt = func(a *fakeACPAgent, _ string) any {
				answers <- a.request("fs/read_text_file", map[string]any{"sessionId": a.sessionID, "path": "/etc/hostname"})
				answers <- a.request("terminal/create", map[string]any{"sessionId": a.sessionID, "command": "true"})
				return map[string]any{"stopReason": "end_turn"}
			}
		})
		h.start("")
		h.submit("turn-1")
		for i := 0; i < 2; i++ {
			if raw := <-answers; !bytes.Contains(raw, []byte(`-32601`)) {
				t.Fatalf("client method served: %s", raw)
			}
		}
		h.untilCompleted()
	})
}

func TestACPElicitationBecomesQuestion(t *testing.T) {
	answers := make(chan json.RawMessage, 1)
	h := newACPHarness(t, func(a *fakeACPAgent) {
		a.onPrompt = func(a *fakeACPAgent, _ string) any {
			answers <- a.request("elicitation/create", map[string]any{"sessionId": a.sessionID, "message": "Which branch?", "requestedSchema": map[string]any{"type": "object", "properties": map[string]any{"branch": map[string]any{"type": "string", "enum": []string{"main", "dev"}}}}})
			return map[string]any{"stopReason": "end_turn"}
		}
	})
	h.start("")
	h.submit("turn-1")
	e := h.next()
	var q Question
	if e.Type != "question.requested" || json.Unmarshal(e.Data, &q) != nil || q.AllowFreeText || strings.Join(q.Options, ",") != "main,dev" {
		t.Fatalf("question %s %s", e.Type, e.Data)
	}
	if err := h.handle(acpCommand("question.respond", "turn-1", "request-3", Answer{QuestionID: q.ID, Text: "free"})); !errors.Is(err, ErrACPDecision) {
		t.Fatalf("free text accepted: %v", err)
	}
	if err := h.handle(acpCommand("question.respond", "turn-1", "request-4", Answer{QuestionID: q.ID, Option: "dev"})); err != nil {
		t.Fatal(err)
	}
	if raw := <-answers; string(raw) != `{"action":"accept","content":{"branch":"dev"}}` {
		t.Fatalf("answer %s", raw)
	}
	h.untilCompleted()
}
