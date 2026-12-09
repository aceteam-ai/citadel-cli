package acpclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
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

func TestOversizedOrOddIDsAreNeverEchoed(t *testing.T) {
	r := newRig(t, 0, &recHandler{})
	long := strings.Repeat("i", 5000)
	for _, id := range []string{`"` + long + `"`, `{"a":1}`, `[1]`, `true`} {
		r.agentLine(`{"jsonrpc":"2.0","id":` + id + `,"method":"echo"}`)
		resp := r.readFromClient()
		var e RPCError
		_ = json.Unmarshal(resp["error"], &e)
		if string(resp["id"]) != "null" || e.Code != CodeInvalidRequest {
			t.Fatalf("id %.20s answered %v", id, resp)
		}
	}
	if r.c.Refusals()[RefusedMalformed] != 4 {
		t.Fatalf("refusals = %v", r.c.Refusals())
	}
	// A number and a short string are echoed as they came.
	r.agentLine(`{"jsonrpc":"2.0","id":-12,"method":"echo"}`)
	if resp := r.readFromClient(); string(resp["id"]) != "-12" {
		t.Fatalf("numeric id answered %v", resp)
	}
}

// A late or foreign response must never complete a call that is waiting for a
// different id.
func TestResponseWithAnUnknownIDDoesNotCompleteAPendingCall(t *testing.T) {
	r := newRig(t, 0, &recHandler{})
	got := make(chan error, 1)
	go func() { got <- r.c.Call(context.Background(), "x", nil, nil) }()
	req := r.readFromClient()
	r.agentLine(`{"jsonrpc":"2.0","id":987654,"result":{}}`)
	waitFor(t, "foreign response refused", func() bool { return r.c.Refusals()[RefusedUnknownResponse] == 1 })
	select {
	case err := <-got:
		t.Fatalf("the call completed on a foreign id: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	r.agentLine(`{"jsonrpc":"2.0","id":` + string(req["id"]) + `,"result":{}}`)
	if err := <-got; err != nil {
		t.Fatal(err)
	}
}

// A peer that floods requests and then stops reading must not be able to hold
// the write lock past a caller's deadline: the call returns, and the writer is
// aborted so the stuck replies are released.
func TestCallGivesUpWhenThePeerStoppedReading(t *testing.T) {
	for name, flood := range map[string]func(i int) string{
		"short-ids": func(i int) string {
			return `{"jsonrpc":"2.0","id":"` + strings.Repeat("k", 200) + `","method":"unknown"}`
		},
		"numeric": func(i int) string {
			return `{"jsonrpc":"2.0","id":` + strings.Repeat("7", 150) + `,"method":"unknown"}`
		},
	} {
		t.Run(name, func(t *testing.T) {
			inR, inW, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			outR, outW, err := os.Pipe() // the "child" never reads outR
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { inW.Close(); inR.Close(); outR.Close(); outW.Close() })
			// Fill the pipe the child never reads, so any client write blocks.
			chunk := make([]byte, 4096)
			for {
				_ = outW.SetWriteDeadline(time.Now().Add(50 * time.Millisecond))
				if _, err := outW.Write(chunk); err != nil {
					break
				}
			}
			_ = outW.SetWriteDeadline(time.Time{})
			var aborted atomic.Bool
			c := New(inR, outW, Options{Handler: &recHandler{}, Abort: func() { aborted.Store(true); _ = outW.Close() }})
			c.Start(context.Background())
			go func() {
				for i := 0; i < 300; i++ {
					if _, err := io.WriteString(inW, flood(i)+"\n"); err != nil {
						return
					}
				}
			}()
			// Let the first replies block holding the write lock.
			time.Sleep(300 * time.Millisecond)
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- c.Call(ctx, "initialize", nil, nil) }()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("the call succeeded against a peer that never answers")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the call is stuck behind a blocked write")
			}
			waitFor(t, "the stuck writer to be aborted", aborted.Load)
		})
	}
}

func TestNotifyGivesUpOnAStuckWrite(t *testing.T) {
	inR, inW, _ := os.Pipe()
	outR, outW, _ := os.Pipe()
	t.Cleanup(func() { inW.Close(); inR.Close(); outR.Close(); outW.Close() })
	c := New(inR, outW, Options{NotifyTimeout: 200 * time.Millisecond, Abort: func() { _ = outW.Close() }})
	c.Start(context.Background())
	// Fill the pipe the peer never reads (a notify is bigger than what is left).
	if f, err := outW.Stat(); err != nil || f == nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		big := strings.Repeat("n", 1<<16)
		for i := 0; i < 4; i++ {
			if err := c.Notify("x", map[string]string{"pad": big}); err != nil {
				return
			}
		}
		t.Error("four 64 KiB notifications fit into an unread pipe")
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Notify is stuck")
	}
}

// stuckWriterClient returns a client whose writer is a pipe nobody reads,
// already full, so any write blocks, plus the agent's side for feeding it lines.
func stuckWriterClient(t *testing.T, o Options) (*Client, io.Writer, *atomic.Bool) {
	t.Helper()
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { inW.Close(); inR.Close(); outR.Close(); outW.Close() })
	chunk := make([]byte, 4096)
	for {
		_ = outW.SetWriteDeadline(time.Now().Add(50 * time.Millisecond))
		if _, err := outW.Write(chunk); err != nil {
			break
		}
	}
	_ = outW.SetWriteDeadline(time.Time{})
	var aborted atomic.Bool
	o.Abort = func() { aborted.Store(true); _ = outW.Close() }
	c := New(inR, outW, o)
	c.Start(context.Background())
	return c, inW, &aborted
}

// The write deadlines are part of the contract: a reply to an agent request
// waits up to 10s for the peer to read, a notification or bounded reply 2s.
func TestWriteDeadlineDefaults(t *testing.T) {
	c := New(strings.NewReader(""), io.Discard, Options{})
	if c.replyTimeout != 10*time.Second || c.notifyTimeout != 2*time.Second {
		t.Fatalf("defaults reply=%v notify=%v, want 10s and 2s", c.replyTimeout, c.notifyTimeout)
	}
}

// A reply to an agent request that the peer will not read is abandoned at the
// reply timeout and the writer aborted, rather than held for ever.
func TestReplyToAnAgentRequestIsAbandonedAtTheReplyTimeout(t *testing.T) {
	_, inW, aborted := stuckWriterClient(t, Options{Handler: &recHandler{}, ReplyTimeout: 250 * time.Millisecond})
	start := time.Now()
	if _, err := io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"echo"}`+"\n"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the stuck reply to abort the writer", aborted.Load)
	if took := time.Since(start); took < 200*time.Millisecond || took > 5*time.Second {
		t.Fatalf("the reply was abandoned after %v, want about the 250ms reply timeout", took)
	}
}

// The reader's own replies (an invalid id here) are bounded: a peer that stops
// reading cannot hold the reader past the notify timeout, so the next message
// is still handled.
func TestBoundedReplyDoesNotHoldTheReaderOnAStuckPeer(t *testing.T) {
	h := &recHandler{}
	_, inW, aborted := stuckWriterClient(t, Options{Handler: h, NotifyTimeout: 250 * time.Millisecond})
	lines := `{"jsonrpc":"2.0","id":{"a":1},"method":"echo"}` + "\n" + `{"jsonrpc":"2.0","method":"after"}` + "\n"
	if _, err := io.WriteString(inW, lines); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the message after the stuck reply to be handled", func() bool { return len(h.notesCopy()) == 1 })
	if !aborted.Load() {
		t.Fatal("the stuck bounded reply did not abort the writer")
	}
}
