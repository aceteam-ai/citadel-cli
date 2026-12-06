package acpclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// rig is a client wired to an in-memory "agent" the test drives by hand.
type rig struct {
	t       *testing.T
	c       *Client
	toAgent *bufio.Reader // what the client wrote
	send    io.WriteCloser
	h       *recHandler
	mu      sync.Mutex
	refused []Refusal
}

type recHandler struct {
	mu     sync.Mutex
	notes  []string
	block  chan struct{}
	called chan string
}

func (h *recHandler) Notification(method string, params json.RawMessage) {
	h.mu.Lock()
	h.notes = append(h.notes, method+" "+string(params))
	h.mu.Unlock()
}

func (h *recHandler) Request(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
	if h.called != nil {
		h.called <- method
	}
	if h.block != nil {
		select {
		case <-h.block:
		case <-ctx.Done():
		}
	}
	switch method {
	case "echo":
		return map[string]string{"ok": "yes"}, nil
	}
	return nil, &RPCError{Code: CodeMethodNotFound, Message: "no"}
}

func (h *recHandler) notesCopy() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.notes...)
}

func newRig(t *testing.T, maxLine int, h *recHandler) *rig {
	t.Helper()
	var handler Handler
	if h != nil {
		handler = h
	}
	clientRead, agentWrite := io.Pipe()
	agentRead, clientWrite := io.Pipe()
	r := &rig{t: t, h: h, toAgent: bufio.NewReader(agentRead), send: agentWrite}
	r.c = New(clientRead, clientWrite, Options{Handler: handler, MaxLine: maxLine, OnRefused: func(x Refusal) {
		r.mu.Lock()
		r.refused = append(r.refused, x)
		r.mu.Unlock()
	}})
	r.c.Start(context.Background())
	t.Cleanup(func() { _ = agentWrite.Close(); _ = clientWrite.Close(); _ = agentRead.Close() })
	return r
}

func (r *rig) agentLine(s string) {
	r.t.Helper()
	if _, err := io.WriteString(r.send, s+"\n"); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) readFromClient() map[string]json.RawMessage {
	r.t.Helper()
	done := make(chan string, 1)
	go func() { l, _ := r.toAgent.ReadString('\n'); done <- l }()
	select {
	case l := <-done:
		var m map[string]json.RawMessage
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			r.t.Fatalf("client wrote %q: %v", l, err)
		}
		return m
	case <-time.After(5 * time.Second):
		r.t.Fatal("client wrote nothing")
		return nil
	}
}

func (r *rig) refusedCopy() []Refusal {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Refusal(nil), r.refused...)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestCallCorrelatesResponseAndDecodesResult(t *testing.T) {
	r := newRig(t, 0, &recHandler{})
	got := make(chan error, 1)
	var out NewSessionResult
	go func() {
		got <- r.c.Call(context.Background(), "session/new", NewSessionParams{Cwd: "/w", McpServers: []json.RawMessage{}}, &out)
	}()
	req := r.readFromClient()
	if string(req["method"]) != `"session/new"` || string(req["jsonrpc"]) != `"2.0"` {
		t.Fatalf("request = %v", req)
	}
	if !strings.Contains(string(req["params"]), `"mcpServers":[]`) {
		t.Fatalf("mcpServers must be an empty array, got %s", req["params"])
	}
	r.agentLine(`{"jsonrpc":"2.0","id":` + string(req["id"]) + `,"result":{"sessionId":"s1"}}`)
	if err := <-got; err != nil || out.SessionID != "s1" {
		t.Fatalf("err %v out %+v", err, out)
	}
}

func TestCallReturnsRPCErrorAndCancelsCleanly(t *testing.T) {
	r := newRig(t, 0, &recHandler{})
	got := make(chan error, 1)
	go func() { got <- r.c.Call(context.Background(), "x", nil, nil) }()
	req := r.readFromClient()
	r.agentLine(`{"jsonrpc":"2.0","id":` + string(req["id"]) + `,"error":{"code":-5,"message":"bad"}}`)
	var re *RPCError
	if err := <-got; !errors.As(err, &re) || re.Code != -5 {
		t.Fatalf("err = %v", err)
	}

	// A cancelled call frees its slot; the late response is an unknown one.
	ctx, cancel := context.WithCancel(context.Background())
	got2 := make(chan error, 1)
	go func() { got2 <- r.c.Call(ctx, "slow", nil, nil) }()
	req2 := r.readFromClient()
	cancel()
	if err := <-got2; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	r.agentLine(`{"jsonrpc":"2.0","id":` + string(req2["id"]) + `,"result":{}}`)
	waitFor(t, "late response refused", func() bool { return r.c.Refusals()[RefusedUnknownResponse] == 1 })
}

func TestStreamEndFailsPendingCall(t *testing.T) {
	r := newRig(t, 0, &recHandler{})
	got := make(chan error, 1)
	go func() { got <- r.c.Call(context.Background(), "x", nil, nil) }()
	r.readFromClient()
	_ = r.send.Close()
	if err := <-got; !errors.Is(err, ErrClosed) {
		t.Fatalf("err = %v", err)
	}
	select {
	case <-r.c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Done not closed")
	}
	if err := r.c.Notify("n", nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("Notify after close = %v", err)
	}
}

func TestNotificationsArriveInOrder(t *testing.T) {
	h := &recHandler{}
	r := newRig(t, 0, h)
	for _, n := range []string{"a", "b", "c"} {
		r.agentLine(`{"jsonrpc":"2.0","method":"` + n + `","params":{"n":1}}`)
	}
	waitFor(t, "three notes", func() bool { return len(h.notesCopy()) == 3 })
	notes := h.notesCopy()
	if !strings.HasPrefix(notes[0], "a ") || !strings.HasPrefix(notes[1], "b ") || !strings.HasPrefix(notes[2], "c ") {
		t.Fatalf("order = %v", notes)
	}
}

func TestAgentRequestAnsweredWithIDEchoedVerbatim(t *testing.T) {
	r := newRig(t, 0, &recHandler{})
	r.agentLine(`{"jsonrpc":"2.0","id":"req-A","method":"echo"}`)
	resp := r.readFromClient()
	if string(resp["id"]) != `"req-A"` || !strings.Contains(string(resp["result"]), `"ok":"yes"`) {
		t.Fatalf("response = %v", resp)
	}
}

// An unknown request must be answered or the agent waits forever.
func TestUnknownAgentRequestGetsMethodNotFound(t *testing.T) {
	r := newRig(t, 0, &recHandler{})
	r.agentLine(`{"jsonrpc":"2.0","id":7,"method":"fs/read_text_file","params":{}}`)
	resp := r.readFromClient()
	var e RPCError
	_ = json.Unmarshal(resp["error"], &e)
	if string(resp["id"]) != "7" || e.Code != CodeMethodNotFound {
		t.Fatalf("response = %v", resp)
	}
	waitFor(t, "unknown method counted", func() bool { return r.c.Refusals()[RefusedUnknownMethod] == 1 })
}

// An oversized line is discarded up to its newline, counted, and the next
// message is processed normally.
func TestOversizedLineRefusedAndNextMessageStillProcessed(t *testing.T) {
	h := &recHandler{}
	r := newRig(t, 256, h)
	r.agentLine(`{"jsonrpc":"2.0","method":"big","params":{"pad":"` + strings.Repeat("x", 200000) + `"}}`)
	r.agentLine(`{"jsonrpc":"2.0","method":"after","params":{}}`)
	waitFor(t, "message after the oversized line", func() bool { return len(h.notesCopy()) == 1 })
	if !strings.HasPrefix(h.notesCopy()[0], "after ") {
		t.Fatalf("notes = %v", h.notesCopy())
	}
	if got := r.refusedCopy(); len(got) != 1 || got[0] != RefusedOversized {
		t.Fatalf("refused = %v", got)
	}
}

func TestMalformedAndUnknownShapesRefusedWithoutStopping(t *testing.T) {
	h := &recHandler{}
	r := newRig(t, 0, h)
	for _, l := range []string{
		`not json`,
		`{"jsonrpc":"1.0","method":"x"}`,
		`[{"jsonrpc":"2.0","method":"x"}]`,
		`{"jsonrpc":"2.0"}`,
		`{"jsonrpc":"2.0","id":3}`,
		`{"jsonrpc":"2.0","id":99,"result":{}}`,
	} {
		r.agentLine(l)
	}
	r.agentLine(`{"jsonrpc":"2.0","method":"alive"}`)
	waitFor(t, "client still reading", func() bool { return len(h.notesCopy()) == 1 })
	s := r.c.Refusals()
	if s[RefusedMalformed] != 5 || s[RefusedUnknownResponse] != 1 {
		t.Fatalf("refusals = %v", s)
	}
	if r.c.Err() != nil {
		t.Fatal("the client stopped")
	}
}

func TestOutgoingMessageOverTheLimitIsRefused(t *testing.T) {
	r := newRig(t, 128, &recHandler{})
	err := r.c.Call(context.Background(), "session/prompt", PromptParams{SessionID: "s", Prompt: []ContentBlock{{Type: "text", Text: strings.Repeat("y", 500)}}}, nil)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v", err)
	}
}

func TestRequestsInFlightAreBounded(t *testing.T) {
	h := &recHandler{block: make(chan struct{}), called: make(chan string, 64)}
	r := newRig(t, 0, h)
	for i := 0; i < MaxInflightRequests; i++ {
		r.agentLine(`{"jsonrpc":"2.0","id":` + string(rune('1'+i)) + `,"method":"echo"}`)
	}
	for i := 0; i < MaxInflightRequests; i++ {
		<-h.called
	}
	r.agentLine(`{"jsonrpc":"2.0","id":100,"method":"echo"}`)
	resp := r.readFromClient()
	var e RPCError
	_ = json.Unmarshal(resp["error"], &e)
	if string(resp["id"]) != "100" || e.Code != CodeBusy {
		t.Fatalf("response = %v", resp)
	}
	close(h.block)
}

func TestClientWithoutAHandlerStillAnswersRequests(t *testing.T) {
	r := newRig(t, 0, nil)
	r.agentLine(`{"jsonrpc":"2.0","id":4,"method":"anything"}`)
	r.agentLine(`{"jsonrpc":"2.0","method":"a-notification"}`)
	resp := r.readFromClient()
	var e RPCError
	_ = json.Unmarshal(resp["error"], &e)
	if string(resp["id"]) != "4" || e.Code != CodeMethodNotFound {
		t.Fatalf("response = %v", resp)
	}
}
