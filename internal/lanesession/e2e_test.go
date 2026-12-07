//go:build unix

package lanesession

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/acpsession"
	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
)

// fakeStarter starts in-process fake ACP agents: no process, no binary.
type fakeStarter struct {
	mu      sync.Mutex
	starts  int
	prompts []string
	reply   func(n int, prompt string) (chunks []string, crash bool)
}

func (s *fakeStarter) Start(acpsession.Spec) (acpsession.Proc, error) {
	s.mu.Lock()
	s.starts++
	s.mu.Unlock()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	p := &fakeProc{in: inW, out: outR, done: make(chan struct{})}
	go func() {
		defer func() { _ = outW.Close(); p.finish(0) }()
		sc := bufio.NewScanner(inR)
		sc.Buffer(make([]byte, 0, 1<<16), 1<<20)
		send := func(v any) {
			b, _ := json.Marshal(v)
			_, _ = outW.Write(append(b, '\n'))
		}
		for sc.Scan() {
			var m struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params struct {
					Prompt []struct{ Text string } `json:"prompt"`
				} `json:"params"`
			}
			if json.Unmarshal(sc.Bytes(), &m) != nil {
				continue
			}
			switch m.Method {
			case "initialize":
				send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}, "authMethods": []any{}}})
			case "session/new":
				send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{"sessionId": "s1"}})
			case "session/prompt":
				text := ""
				if len(m.Params.Prompt) > 0 {
					text = m.Params.Prompt[0].Text
				}
				s.mu.Lock()
				s.prompts = append(s.prompts, text)
				n := len(s.prompts)
				s.mu.Unlock()
				chunks, crash := s.reply(n, text)
				for _, c := range chunks {
					send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "s1",
						"update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": c}}}})
				}
				if crash {
					p.finish(3)
					return
				}
				send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{"stopReason": "end_turn"}})
			}
		}
	}()
	return p, nil
}

func (s *fakeStarter) counts() (starts int, prompts []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.starts, append([]string(nil), s.prompts...)
}

type fakeProc struct {
	in   *io.PipeWriter
	out  *io.PipeReader
	once sync.Once
	done chan struct{}
	exit acpsession.ExitInfo
}

func (p *fakeProc) finish(code int) {
	p.once.Do(func() {
		p.exit = acpsession.ExitInfo{Code: code}
		close(p.done)
		_ = p.out.Close()
	})
}
func (p *fakeProc) Stdin() io.WriteCloser     { return p.in }
func (p *fakeProc) Stdout() io.ReadCloser     { return p.out }
func (p *fakeProc) Done() <-chan struct{}     { return p.done }
func (p *fakeProc) Exit() acpsession.ExitInfo { <-p.done; return p.exit }
func (p *fakeProc) Terminate() error          { p.finish(-1); _ = p.in.Close(); return nil }
func (p *fakeProc) Kill() error               { p.finish(-1); _ = p.in.Close(); return nil }

func newSupervisor(t *testing.T, b *Bridge, st acpsession.Starter) *acpsession.Supervisor {
	t.Helper()
	reg, err := harnessregistry.Default()
	if err != nil {
		t.Fatal(err)
	}
	e, ok := reg.Lookup("agy")
	if !ok {
		t.Fatal("no seat entry")
	}
	s, err := acpsession.New(acpsession.Config{
		Entry: e, Binary: "/nonexistent/agy", Dir: t.TempDir(),
		Identity: acpsession.Identity{User: "tester", Home: t.TempDir(), Path: "/usr/bin"},
		Work:     b, Sink: b, Starter: st,
		Backoff:   acpsession.Backoff{Initial: time.Millisecond, Max: 2 * time.Millisecond, StableAfter: time.Hour, MaxConsecutiveFailures: 5},
		StopGrace: 200 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func runLane(t *testing.T, s *acpsession.Supervisor) (cancel func(), done <-chan error) {
	t.Helper()
	ctx, c := context.WithCancel(context.Background())
	ch := make(chan error, 1)
	go func() { ch <- s.Run(ctx) }()
	t.Cleanup(func() {
		c()
		select {
		case <-ch:
		case <-time.After(10 * time.Second):
		}
	})
	return c, ch
}

func echo(n int, prompt string) ([]string, bool) { return []string{"echo:", prompt}, false }

// The whole path: an inbox message runs as exactly one turn of the harness, the
// final output goes back to the sender, and the lane reports busy then idle.
func TestInboxMessageRunsOneTurnAndTheReplyComesBack(t *testing.T) {
	p := &fakePlatform{inbox: []Inbox{{Messages: []InboxMessage{msg("m1", "ann", "ann~1", "do A")}}, {}, {Messages: []InboxMessage{msg("m2", "bob", "", "do B")}}}}
	b := newBridge(t, p, nil)
	if err := b.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Each turn takes a moment, so the busy state outlives the heartbeat gap and
	// is reported (a faster turn would be coalesced into the latest state).
	st := &fakeStarter{reply: func(n int, prompt string) ([]string, bool) {
		time.Sleep(80 * time.Millisecond)
		return echo(n, prompt)
	}}
	runLane(t, newSupervisor(t, b, st))
	eventually(t, "both replies", func() bool { return len(p.sent()) == 2 })
	_, prompts := st.counts()
	if fmt.Sprint(prompts) != "[do A do B]" {
		t.Fatalf("the harness received %v, want each message exactly once", prompts)
	}
	got := p.sent()
	if got[0] != (Outgoing{To: "ann~1", Body: "echo:do A", ReplyTo: "m1"}) || got[1] != (Outgoing{To: "bob", Body: "echo:do B", ReplyTo: "m2"}) {
		t.Fatalf("replies = %+v", got)
	}
	collapse := func() string {
		var states []string
		for _, h := range p.heartbeats() {
			if len(states) == 0 || states[len(states)-1] != h.hb.State {
				states = append(states, h.hb.State)
			}
		}
		return strings.Join(states, ",")
	}
	eventually(t, "the lane to report idle, busy, idle", func() bool { return strings.HasPrefix(collapse(), "idle,busy,idle") })
	eventually(t, "the turn events", func() bool {
		var progress, message bool
		for _, e := range p.allEvents() {
			progress = progress || e["type"] == "progress"
			message = message || e["type"] == "message"
		}
		return progress && message
	})
}

// An idle lane makes no harness call: the child is not even started until
// there is a message.
func TestIdleLaneNeverStartsTheHarness(t *testing.T) {
	p := &fakePlatform{}
	b := newBridge(t, p, nil)
	_ = b.Start(context.Background())
	st := &fakeStarter{reply: echo}
	runLane(t, newSupervisor(t, b, st))
	time.Sleep(150 * time.Millisecond)
	if n, _ := st.counts(); n != 0 {
		t.Fatalf("the harness was started %d times with nothing to do", n)
	}
	if b.Stats().InboxCalls < 2 {
		t.Fatalf("the inbox was polled %d times", b.Stats().InboxCalls)
	}
}

// A harness that crashes mid-turn gets its message reported as failed, once; the
// message is not run again, and the next message runs on a fresh child.
func TestCrashedTurnIsReportedNotRetried(t *testing.T) {
	p := &fakePlatform{inbox: []Inbox{{Messages: []InboxMessage{msg("m1", "ann", "", "boom")}}, {}, {Messages: []InboxMessage{msg("m2", "ann", "", "fine")}}}}
	b := newBridge(t, p, nil)
	_ = b.Start(context.Background())
	st := &fakeStarter{reply: func(n int, prompt string) ([]string, bool) {
		if prompt == "boom" {
			return []string{"partial output must not leak"}, true
		}
		return []string{"ok"}, false
	}}
	runLane(t, newSupervisor(t, b, st))
	eventually(t, "both replies", func() bool { return len(p.sent()) == 2 })
	starts, prompts := st.counts()
	if fmt.Sprint(prompts) != "[boom fine]" || starts != 2 {
		t.Fatalf("prompts = %v starts = %d: the crashed message must not be re-sent and the next must get a new child", prompts, starts)
	}
	first := p.sent()[0]
	if first.ReplyTo != "m1" || strings.Contains(first.Body, "partial") || !strings.Contains(first.Body, "not retried") {
		t.Fatalf("first reply = %+v", first)
	}
	if p.sent()[1].Body != "ok" {
		t.Fatalf("second reply = %+v", p.sent()[1])
	}
}
