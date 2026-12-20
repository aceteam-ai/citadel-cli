package cirunner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeEngine records engine calls and hands out controllable slot processes.
type fakeEngine struct {
	mu        sync.Mutex
	starts    [][]string
	runs      [][]string
	procs     map[string]*fakeProc
	startErr  error
	runErr    error
	stopBlock <-chan struct{}
}

func newFakeEngine() *fakeEngine { return &fakeEngine{procs: map[string]*fakeProc{}} }

type closeBuffer struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	closed bool
}

func (c *closeBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, errors.New("closed")
	}
	return c.buf.Write(p)
}

func (c *closeBuffer) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return nil
}

func (c *closeBuffer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

type fakeProc struct {
	stdin *closeBuffer
	outR  *io.PipeReader
	outW  *io.PipeWriter
	once  sync.Once
	exit  chan struct{}
}

func (p *fakeProc) Stdin() io.WriteCloser { return p.stdin }
func (p *fakeProc) Output() io.Reader     { return p.outR }
func (p *fakeProc) Wait() error           { <-p.exit; return nil }

func (p *fakeProc) say(line string) { _, _ = io.WriteString(p.outW, line+"\n") }

func (p *fakeProc) exitNow() {
	p.once.Do(func() {
		_ = p.outW.Close()
		close(p.exit)
	})
}

func nameArg(args []string) string {
	for i, a := range args {
		if a == "--name" && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func (e *fakeEngine) Start(ctx context.Context, args []string) (SlotProc, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.startErr != nil {
		return nil, e.startErr
	}
	e.starts = append(e.starts, append([]string(nil), args...))
	r, w := io.Pipe()
	p := &fakeProc{stdin: &closeBuffer{}, outR: r, outW: w, exit: make(chan struct{})}
	e.procs[nameArg(args)] = p
	return p, nil
}

func (e *fakeEngine) Run(ctx context.Context, args ...string) error {
	e.mu.Lock()
	e.runs = append(e.runs, append([]string(nil), args...))
	if len(args) > 0 && args[0] == "stop" && e.stopBlock != nil {
		block := e.stopBlock
		e.mu.Unlock()
		<-block // Simulates a job helper holding the command pipe open past cancellation.
		return nil
	}
	if e.runErr != nil {
		err := e.runErr
		e.mu.Unlock()
		return err
	}
	var p *fakeProc
	if len(args) > 0 && args[0] == "stop" {
		p = e.procs[args[len(args)-1]]
	}
	e.mu.Unlock()
	if p != nil {
		p.exitNow()
	}
	return nil
}

func (e *fakeEngine) proc(id string) *fakeProc {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.procs[ContainerName(id)]
}

func (e *fakeEngine) ranWith(prefix ...string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range e.runs {
		if len(r) >= len(prefix) && strings.Join(r[:len(prefix)], " ") == strings.Join(prefix, " ") {
			return true
		}
	}
	return false
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
