package declaredsession

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Only injected adapters and in-memory channels; no native PTY or process.
type orderedOutputChild struct {
	*fakeHolderChild
	read   func(context.Context, []byte) (int, error)
	resize func(uint16, uint16) error
}

func (f orderedOutputChild) Read(ctx context.Context, data []byte) (int, error) {
	return f.read(ctx, data)
}

func (f orderedOutputChild) Resize(cols, rows uint16) error { return f.resize(cols, rows) }

func nextOutputPart(t *testing.T, parts <-chan outputPart) outputPart {
	t.Helper()
	select {
	case part := <-parts:
		return part
	case <-time.After(time.Second):
		t.Fatal("synthetic output stream produced no part")
		return outputPart{}
	}
}

func TestOrderedOutputFactoryUsesSharedReadAndResizeStream(t *testing.T) {
	h, _ := holderFixture()
	h.declaration.Harness = "codex"
	h.spawn = func(Declaration, []string, []string, uint64) (holderChild, error) {
		return &screenWaitingChild{newFakeChild()}, nil
	}
	t.Cleanup(func() {
		if h.terminal != nil {
			h.terminal.stop()
		}
		if h.readCancel != nil {
			h.readCancel()
			<-h.readDone
		}
		h.retireObservation("fixture_retired")
	})
	if err := h.startChild(); err != nil || h.terminal.output == nil || h.terminal.output.parts != h.parts || h.terminal.output.generation != h.state.ChildGeneration {
		t.Fatal("holder factory did not share the generation output stream")
	}
	holderFrame(t, h, "")
	model := h.screen
	if !h.enqueueResize(100, 30) || h.observeScreen().ScreenAvailable || h.screen != model || model.term.Width() != 80 {
		t.Fatal("resize request applied geometry before its ordered marker")
	}
	part := nextOutputPart(t, h.parts)
	if part.resize == nil || part.resize.Outcome != "applied" || !h.output(part) || h.screen != model || model.term.Width() != 100 || model.term.Height() != 30 || len(h.resizePending) != 0 || !h.observeScreen().ScreenAvailable {
		t.Fatal("ordered marker did not resize the existing model")
	}
	if len(h.terminal.resizes) != 0 {
		t.Fatal("ordered resize also escaped through the unordered result queue")
	}
}

func TestOrderedOutputResizeFollowsPriorReadAndPreservesLedgerAndConsole(t *testing.T) {
	h := holderScreenFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	entered, release, resized := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var released sync.Once
	t.Cleanup(func() { released.Do(func() { close(release) }) })
	readBefore, readAfter := false, false
	child := orderedOutputChild{fakeHolderChild: newFakeChild()}
	child.read = func(readCtx context.Context, data []byte) (int, error) {
		if !readBefore {
			readBefore = true
			close(entered)
			select {
			case <-release:
				return copy(data, modelFrame("before resize")), nil
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}
		select {
		case <-resized:
			if !readAfter {
				readAfter = true
				return copy(data, modelFrame("after resize")), nil
			}
		case <-readCtx.Done():
			return 0, readCtx.Err()
		}
		<-readCtx.Done()
		return 0, readCtx.Err()
	}
	child.resize = func(cols, rows uint16) error {
		if cols != 100 || rows != 30 {
			t.Error("worker changed fixture dimensions")
		}
		close(resized)
		return nil
	}
	stream := newTerminalOutput(child, h.state.ChildGeneration, h.parts)
	terminal := newTerminalIOWithOutput(context.Background(), child, h.state.ChildGeneration, stream)
	terminal.epoch.Store(h.epoch)
	h.child, h.terminal = child, terminal
	done := make(chan struct{})
	go stream.read(ctx, done)
	t.Cleanup(func() { cancel(); terminal.stop(); <-done })
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("synthetic read did not begin")
	}
	ledger := h.inputLedger
	if _, err := ledger.input(time.Now(), strings.Repeat("a", 32), []byte("unsubmitted fixture")); err != nil {
		t.Fatal(err)
	}
	before := ledger.observation()
	model := h.screen
	if !h.enqueueResize(100, 30) || h.observeScreen().ScreenAvailable {
		t.Fatal("pending ordered resize retained current screen evidence")
	}
	released.Do(func() { close(release) })
	first := nextOutputPart(t, h.parts)
	if first.resize != nil || string(first.data) != modelFrame("before resize") || !h.output(first) || model.term.Width() != 80 {
		t.Fatal("pre-resize read was reordered or interpreted at new dimensions")
	}
	marker := nextOutputPart(t, h.parts)
	sequence, consoleBytes := h.sequence, len(h.consolePending)
	if marker.resize == nil || marker.resize.Outcome != "applied" || !h.output(marker) || h.screen != model || model.term.Width() != 100 || h.sequence != sequence || len(h.consolePending) != consoleBytes {
		t.Fatal("resize marker reset the observer or leaked into console output")
	}
	last := nextOutputPart(t, h.parts)
	if last.resize != nil || string(last.data) != modelFrame("after resize") || !h.output(last) || !strings.Contains(h.screen.observe().Text, "after resize") {
		t.Fatal("post-resize read preceded its geometry marker")
	}
	if h.inputLedger != ledger || ledger.observation() != before || h.observeScreen().InputState != "draft" || before.UnconfirmedInputBytes == 0 {
		t.Fatal("ordered resize reset generation accounting or erased input debt")
	}
}

func TestOrderedOutputBackpressureExpiresResizeBeforeEffectAndPassesBarrier(t *testing.T) {
	parts := make(chan outputPart, 1)
	parts <- outputPart{data: []byte("already queued")}
	entered := make(chan struct{})
	var calls atomic.Int32
	child := orderedOutputChild{fakeHolderChild: newFakeChild()}
	child.read = func(context.Context, []byte) (int, error) { close(entered); return 1, nil }
	child.resize = func(uint16, uint16) error { calls.Add(1); return nil }
	stream := newTerminalOutput(child, 7, parts)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go stream.read(ctx, done)
	terminal := newTerminalIOWithOutput(context.Background(), child, 7, stream)
	terminal.epoch.Store(3)
	t.Cleanup(func() { cancel(); terminal.stop(); <-done })
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("synthetic read did not hold output gate")
	}
	terminal.queue <- inputOperation{resizeID: 1, epoch: 3, cols: 90, rows: 30, until: time.Now().Add(10 * time.Millisecond)}
	barrier := make(chan struct{})
	terminal.enqueue(inputOperation{barrier: barrier})
	select {
	case <-barrier:
	case <-time.After(time.Second):
		t.Fatal("console backpressure stranded controller handoff")
	}
	if calls.Load() != 0 {
		t.Fatal("resize effect bypassed the blocked output gate")
	}
	result := nextResizeDelivery(t, terminal)
	if result.Outcome != "expired" || calls.Load() != 0 || len(parts) != 1 {
		t.Fatal("blocked resize executed, lost console bytes or invented applied proof")
	}
}

func TestOrderedOutputLostMarkerDoesNotBlockBarrierOrRestoreScreen(t *testing.T) {
	h := holderScreenFixture(t)
	h.parts = make(chan outputPart, 1)
	h.parts <- outputPart{generation: h.state.ChildGeneration, data: []byte("queued")}
	child := newFakeChild()
	stream := newTerminalOutput(child, h.state.ChildGeneration, h.parts)
	terminal := newTerminalIOWithOutput(context.Background(), child, h.state.ChildGeneration, stream)
	terminal.epoch.Store(h.epoch)
	defer terminal.stop()
	h.terminal = terminal
	if !h.enqueueResize(100, 30) {
		t.Fatal("fixture resize refused")
	}
	barrier := make(chan struct{})
	terminal.enqueue(inputOperation{barrier: barrier})
	select {
	case <-barrier:
	case <-time.After(time.Second):
		t.Fatal("lost ordered marker blocked controller barrier")
	}
	if !terminal.resizeLost.Load() || h.observeScreen().ScreenAvailable || h.enqueueResize(80, 24) || len(h.resizePending) != 1 {
		t.Fatal("lost ordered marker became current geometry evidence")
	}
}

func TestOrderedOutputDeadlinePollAndInvalidAdapterResults(t *testing.T) {
	for _, mode := range []string{"deadline then data", "EOF with data", "adapter error", "negative count", "oversized count"} {
		t.Run(mode, func(t *testing.T) {
			parts := make(chan outputPart, 2)
			calls := 0
			child := orderedOutputChild{fakeHolderChild: newFakeChild()}
			child.read = func(ctx context.Context, data []byte) (int, error) {
				calls++
				switch mode {
				case "deadline then data":
					if calls == 1 {
						<-ctx.Done()
						return 0, ctx.Err()
					}
					if calls == 2 {
						return copy(data, "fixture"), nil
					}
					<-ctx.Done()
					return 0, ctx.Err()
				case "EOF with data":
					return copy(data, "fixture"), io.EOF
				case "adapter error":
					return 0, errors.New("private adapter fixture diagnostic")
				case "negative count":
					return -1, nil
				default:
					return len(data) + 1, nil
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go newTerminalOutput(child, 7, parts).read(ctx, done)
			t.Cleanup(func() { cancel(); <-done })
			part := nextOutputPart(t, parts)
			if part.generation != 7 || part.resize != nil {
				t.Fatal("read lost generation binding")
			}
			if mode == "deadline then data" {
				if part.err != nil || string(part.data) != "fixture" {
					t.Fatal("poll deadline became terminal failure")
				}
			} else if part.err == nil {
				t.Fatal("terminal adapter failure was suppressed")
			}
			if mode == "EOF with data" && (string(part.data) != "fixture" || !isTerminalEOF(part.err)) {
				t.Fatal("final bytes or EOF lost")
			}
		})
	}
}

func TestOrderedOutputMarkerCannotReviveRetiredOrUnorderedModel(t *testing.T) {
	for _, mode := range []string{"retired", "unordered", "mixed data", "oversized geometry"} {
		t.Run(mode, func(t *testing.T) {
			h := holderScreenFixture(t)
			h.terminal.output = newTerminalOutput(h.child, h.state.ChildGeneration, h.parts)
			holderFrame(t, h, "")
			cols := uint16(100)
			if mode == "oversized geometry" {
				cols = maxScreenCols + 1
			}
			if !h.enqueueResize(cols, 30) {
				t.Fatal("fixture resize refused")
			}
			result := h.resizePending[0]
			result.Outcome = "applied"
			part := outputPart{generation: result.Generation, resize: &result}
			switch mode {
			case "retired":
				h.retireScreen("output_unavailable")
			case "unordered":
				h.recordResize(result)
			case "mixed data":
				part.data = []byte("must not become console")
			}
			if mode != "unordered" {
				h.output(part)
			}
			if h.screen != nil || h.observeScreen().ScreenAvailable {
				t.Fatal("invalid resize evidence restored a current model")
			}
		})
	}
}

func TestOrderedOutputResizePreservesPartialParserAndInputUncertainty(t *testing.T) {
	h := holderScreenFixture(t)
	h.terminal.output = newTerminalOutput(h.child, h.state.ChildGeneration, h.parts)
	holderFrame(t, h, "")
	ledger, model := h.inputLedger, h.screen
	if _, err := ledger.input(time.Now(), strings.Repeat("a", 32), []byte("unsubmitted fixture")); err != nil {
		t.Fatal(err)
	}
	before := ledger.observation()
	h.screenOutput(outputPart{generation: h.state.ChildGeneration, data: []byte("\x1b[")})
	if !h.enqueueResize(100, 30) {
		t.Fatal("fixture resize refused")
	}
	result := h.resizePending[0]
	result.Outcome = "applied"
	h.output(outputPart{generation: result.Generation, resize: &result})
	if h.screen != model || model.term.Width() != 100 || h.observeScreen().ScreenAvailable || ledger.observation() != before {
		t.Fatal("resize reset the parser or ledger to erase partial evidence")
	}
	h.screenOutput(outputPart{generation: h.state.ChildGeneration, data: []byte("2J\x1b[H" + modelRule + "\r\n> \r\n" + modelRule + "\r\n")})
	if h.observeScreen().InputState != "unknown" || !h.observeScreen().ScreenAvailable || ledger.observation() != before {
		t.Fatal("completed redraw or successful resize became submit proof")
	}
}

func TestOrderedOutputReusesIdleBufferButNeverQueuedData(t *testing.T) {
	parts := make(chan outputPart, 2)
	var idleBuffer *byte
	calls := 0
	child := orderedOutputChild{fakeHolderChild: newFakeChild()}
	child.read = func(ctx context.Context, data []byte) (int, error) {
		calls++
		if calls == 1 {
			idleBuffer = &data[0]
		}
		if calls <= 3 && idleBuffer != &data[0] {
			t.Error("idle poll allocated another output chunk")
		}
		switch calls {
		case 1, 2:
			return 0, context.DeadlineExceeded
		case 3:
			return copy(data, "first"), nil
		case 4:
			if idleBuffer == &data[0] {
				t.Error("queued data buffer was reused")
			}
			return copy(data, "next"), nil
		default:
			<-ctx.Done()
			return 0, ctx.Err()
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go newTerminalOutput(child, 7, parts).read(ctx, done)
	t.Cleanup(func() { cancel(); <-done })
	first, next := nextOutputPart(t, parts), nextOutputPart(t, parts)
	if string(first.data) != "first" || string(next.data) != "next" {
		t.Fatal("queued output bytes were overwritten")
	}
}
