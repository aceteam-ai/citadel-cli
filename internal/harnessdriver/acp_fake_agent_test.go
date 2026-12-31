package harnessdriver

import (
	"bufio"
	"encoding/json"
	"io"
	"strconv"
	"sync"
	"testing"
	"time"
)

// fakeACPAgent is a protocol-complete synthetic Agent Client Protocol agent.
// It speaks newline-delimited JSON-RPC over the supplied pipes and runs a
// scripted prompt handler; no vendor CLI is involved.
type fakeACPAgent struct {
	t           *testing.T
	in          io.Reader
	out         io.WriteCloser
	wmu         sync.Mutex
	loadSession bool
	version     int
	sessionID   string
	// onLoad runs during session/load before the answer (history replay).
	onLoad func(a *fakeACPAgent)
	// onPrompt runs on its own goroutine and returns the session/prompt result.
	// A nil result means the handler closed the stream instead of answering.
	onPrompt func(a *fakeACPAgent, text string) any

	mu       sync.Mutex
	calls    []fakeACPMessage
	notes    chan fakeACPMessage
	pending  map[string]chan json.RawMessage
	nextID   int
	replies  map[string]json.RawMessage
	closed   bool
	finished chan struct{}
}

type fakeACPMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

func newFakeACPAgent(t *testing.T, in io.Reader, out io.WriteCloser) *fakeACPAgent {
	return &fakeACPAgent{t: t, in: in, out: out, version: 1, sessionID: "fake-session-1", notes: make(chan fakeACPMessage, 16), pending: map[string]chan json.RawMessage{}, replies: map[string]json.RawMessage{}, finished: make(chan struct{})}
}

func (a *fakeACPAgent) run() {
	defer close(a.finished)
	s := bufio.NewScanner(a.in)
	s.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for s.Scan() {
		var m fakeACPMessage
		if json.Unmarshal(s.Bytes(), &m) != nil {
			a.t.Errorf("fake agent got malformed line")
			continue
		}
		switch {
		case m.Method != "" && len(m.ID) > 0:
			a.mu.Lock()
			a.calls = append(a.calls, m)
			a.mu.Unlock()
			a.serve(m)
		case m.Method != "":
			a.notes <- m
		default:
			a.mu.Lock()
			ch := a.pending[string(m.ID)]
			delete(a.pending, string(m.ID))
			a.replies[string(m.ID)] = m.Result
			a.mu.Unlock()
			if ch != nil {
				if m.Error != nil {
					ch <- json.RawMessage(`{"error":` + string(m.Error) + `}`)
				} else {
					ch <- m.Result
				}
			}
		}
	}
}

func (a *fakeACPAgent) serve(m fakeACPMessage) {
	switch m.Method {
	case "initialize":
		a.reply(m.ID, map[string]any{"protocolVersion": a.version, "agentCapabilities": map[string]any{"loadSession": a.loadSession, "promptCapabilities": map[string]any{}}, "authMethods": []any{}})
	case "session/new":
		a.reply(m.ID, map[string]any{"sessionId": a.sessionID})
	case "session/load":
		if a.onLoad != nil {
			a.onLoad(a)
		}
		a.reply(m.ID, nil)
	case "session/prompt":
		var p struct {
			Prompt []struct {
				Text string `json:"text"`
			} `json:"prompt"`
		}
		_ = json.Unmarshal(m.Params, &p)
		text := ""
		if len(p.Prompt) > 0 {
			text = p.Prompt[0].Text
		}
		go func() {
			result := a.onPrompt(a, text)
			if result != nil {
				a.reply(m.ID, result)
			}
		}()
	default:
		a.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
	}
}

func (a *fakeACPAgent) send(v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		a.t.Error(err)
		return
	}
	a.wmu.Lock()
	defer a.wmu.Unlock()
	if a.closed {
		return
	}
	_, _ = a.out.Write(append(raw, '\n'))
}

func (a *fakeACPAgent) reply(id json.RawMessage, result any) {
	a.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

// update sends one session/update notification for the agent's session.
func (a *fakeACPAgent) update(body map[string]any) {
	a.send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": a.sessionID, "update": body}})
}

// request sends an agent-to-client request and waits for its result.
func (a *fakeACPAgent) request(method string, params any) json.RawMessage {
	a.mu.Lock()
	a.nextID++
	id := "\"agent-" + strconv.Itoa(a.nextID) + "\""
	ch := make(chan json.RawMessage, 1)
	a.pending[id] = ch
	a.mu.Unlock()
	a.send(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(id), "method": method, "params": params})
	select {
	case r := <-ch:
		return r
	case <-time.After(5 * time.Second):
		a.t.Errorf("no answer to %s", method)
		return nil
	}
}

// waitNotification waits for the next client notification.
func (a *fakeACPAgent) waitNotification() fakeACPMessage {
	select {
	case m := <-a.notes:
		return m
	case <-time.After(5 * time.Second):
		a.t.Errorf("no notification from client")
		return fakeACPMessage{}
	}
}

// die closes the agent's stdout, as a crashed process would.
func (a *fakeACPAgent) die() {
	a.wmu.Lock()
	defer a.wmu.Unlock()
	a.closed = true
	_ = a.out.Close()
}

func (a *fakeACPAgent) methods() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, 0, len(a.calls))
	for _, c := range a.calls {
		out = append(out, c.Method)
	}
	return out
}

func (a *fakeACPAgent) call(method string) fakeACPMessage {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, c := range a.calls {
		if c.Method == method {
			return c
		}
	}
	return fakeACPMessage{}
}

func permissionParams(sessionID, kind string, options ...[2]string) map[string]any {
	opts := []any{}
	for _, o := range options {
		opts = append(opts, map[string]any{"optionId": o[0], "name": o[0], "kind": o[1]})
	}
	return map[string]any{"sessionId": sessionID, "toolCall": map[string]any{"toolCallId": "call-1", "title": "synthetic", "kind": kind}, "options": opts}
}

// permissionOutcome decodes the client's answer to request_permission.
func permissionOutcome(t *testing.T, raw json.RawMessage) (string, string) {
	t.Helper()
	var r struct {
		Outcome struct {
			Outcome  string `json:"outcome"`
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatalf("permission answer: %v", err)
	}
	return r.Outcome.Outcome, r.Outcome.OptionID
}
