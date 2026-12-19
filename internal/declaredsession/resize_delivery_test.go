package declaredsession

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// All terminal effects are injected fakes; no native process, PTY or socket.
type resizeFixtureChild struct {
	*fakeHolderChild
	onResize func(uint16, uint16) error
}

func (f resizeFixtureChild) Resize(cols, rows uint16) error { return f.onResize(cols, rows) }

func nextResizeDelivery(t *testing.T, terminal *terminalIO) resizeDelivery {
	t.Helper()
	select {
	case result := <-terminal.resizes:
		return result
	case <-time.After(time.Second):
		t.Fatal("fake resize produced no acknowledgement")
		return resizeDelivery{}
	}
}

func TestResizeDeliveryWorkerReportsOnlyBoundedOutcomes(t *testing.T) {
	for _, outcome := range []string{"applied", "resize_failed", "expired", "revoked", "cancelled"} {
		t.Run(outcome, func(t *testing.T) {
			calls := 0
			child := resizeFixtureChild{newFakeChild(), func(cols, rows uint16) error {
				calls++
				if cols != 90 || rows != 30 {
					t.Error("worker changed requested dimensions")
				}
				if outcome == "resize_failed" {
					return errors.New("private adapter fixture diagnostic")
				}
				return nil
			}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			terminal := &terminalIO{child: child, generation: 7, resizes: make(chan resizeDelivery, 1)}
			terminal.epoch.Store(3)
			op := inputOperation{resizeID: 5, epoch: 3, cols: 90, rows: 30, until: time.Now().Add(time.Second)}
			switch outcome {
			case "expired":
				op.until = time.Now().Add(-time.Second)
			case "revoked":
				op.epoch--
			case "cancelled":
				cancel()
			}
			terminal.applyResize(ctx, op)
			result := nextResizeDelivery(t, terminal)
			if result.ID != op.resizeID || result.Epoch != op.epoch || result.Generation != 7 || result.Cols != 90 || result.Rows != 30 || result.Outcome != outcome {
				t.Fatal("resize acknowledgement lost binding or result")
			}
			wantCalls := 0
			if outcome == "applied" || outcome == "resize_failed" {
				wantCalls = 1
			}
			if calls != wantCalls {
				t.Fatal("refused resize ran or resize was retried")
			}
			raw, err := json.Marshal(result)
			if err != nil || strings.Contains(string(raw), "private") {
				t.Fatal("adapter diagnostic entered acknowledgement")
			}
		})
	}
}

func TestResizeDeliveryActualQueueBindsAndPreservesInputDebt(t *testing.T) {
	h := holderScreenFixture(t)
	holderFrame(t, h, "")
	viewer := testViewer(strings.Repeat("a", 32), false)
	h.viewers[viewer.id], h.controller = viewer, viewer.id
	terminal := newTerminalIO(context.Background(), newFakeChild(), h.state.ChildGeneration)
	defer terminal.stop()
	terminal.epoch.Store(h.epoch)
	h.terminal = terminal
	input := frame("input")
	input.Data = []byte("synthetic draft\r")
	if reply := h.viewerOperation(holderRequest{viewer: viewer, frame: input}); reply.err != nil {
		t.Fatal("fixture input refused")
	}
	h.recordDelivery(nextInputDelivery(t, terminal))
	before := h.inputLedger.observation()
	request := frame("resize")
	request.Cols, request.Rows = 90, 30
	if reply := h.viewerOperation(holderRequest{viewer: viewer, frame: request}); reply.err != nil || len(h.resizePending) != 1 || h.screenReason != "resize_unconfirmed" {
		t.Fatal("actual holder path failed to record resize admission")
	}
	result := nextResizeDelivery(t, terminal)
	h.epoch++ // A completed operation retains its admitted controller epoch.
	h.recordResize(result)
	if len(h.resizePending) != 0 || h.resizeLast != result || h.screenReason != "resize_redraw_unverified" || result.Outcome != "applied" {
		t.Fatal("actual serial worker acknowledgement was not reconciled")
	}
	h.startScreen()
	if h.screen != nil || h.observeScreen().InputState != "unknown" || h.inputLedger.observation() != before || before.UnconfirmedInputBytes == 0 {
		t.Fatal("resize acknowledgement recreated screen or cleared input debt")
	}
}

func TestResizeDeliveryRejectsMisboundDuplicateAndReorderedResults(t *testing.T) {
	for _, mode := range []string{"id", "epoch", "cols", "rows", "outcome", "duplicate", "reordered", "lost"} {
		t.Run(mode, func(t *testing.T) {
			h := holderScreenFixture(t)
			holderFrame(t, h, "")
			if !h.enqueueResize(80, 24) {
				t.Fatal("fixture resize refused")
			}
			result := h.resizePending[0]
			result.Outcome = "applied"
			switch mode {
			case "id":
				result.ID++
			case "epoch":
				result.Epoch++
			case "cols":
				result.Cols++
			case "rows":
				result.Rows++
			case "outcome":
				result.Outcome = "submitted"
			case "duplicate":
				h.recordResize(result)
			case "reordered":
				if !h.enqueueResize(80, 24) {
					t.Fatal("second fixture resize refused")
				}
				result.ID++
			case "lost":
				h.terminal.resizeLost.Store(true)
			}
			h.recordResize(result)
			if !h.resizeInvalid || h.screen != nil || h.observeScreen().ScreenAvailable || h.enqueueResize(80, 24) {
				t.Fatal("invalid result retained current observation or admitted a new resize")
			}
		})
	}
}

func TestResizeDeliveryOldGenerationAndFailureNeverRestoreScreen(t *testing.T) {
	h := holderScreenFixture(t)
	holderFrame(t, h, "")
	h.enqueueResize(80, 24)
	result := h.resizePending[0]
	result.Outcome = "applied"
	result.Generation--
	h.recordResize(result)
	if len(h.resizePending) != 1 || h.resizeInvalid || h.screen == nil || h.observeScreen().ScreenAvailable {
		t.Fatal("old generation changed current resize state")
	}
	result.Generation++
	result.Outcome = "resize_failed"
	h.recordResize(result)
	if h.resizeLast != result || h.screenReason != "resize_failed" || h.screen != nil || h.observeScreen().ScreenAvailable {
		t.Fatal("failed same-size resize left current screen evidence")
	}
}

func TestResizeDeliveryBackpressureNeverBlocksBarrierOrRetirement(t *testing.T) {
	terminal := newTerminalIO(context.Background(), newFakeChild(), 7)
	defer terminal.stop()
	terminal.epoch.Store(3)
	for i := 0; i < cap(terminal.resizes); i++ {
		terminal.resizes <- resizeDelivery{}
	}
	if !terminal.enqueue(inputOperation{resizeID: 1, epoch: 3, cols: 80, rows: 24}) {
		t.Fatal("fixture queue unexpectedly full")
	}
	barrier := make(chan struct{})
	terminal.enqueue(inputOperation{barrier: barrier})
	select {
	case <-barrier:
	case <-time.After(time.Second):
		t.Fatal("resize acknowledgement backpressure blocked barrier")
	}
	if !terminal.resizeLost.Load() || len(terminal.resizes) != cap(terminal.resizes) {
		t.Fatal("resize result overflow was not bounded and marked lost")
	}
	h := holderScreenFixture(t)
	holderFrame(t, h, "")
	h.terminal.resizeLost.Store(true)
	if h.observeScreen().ScreenAvailable || h.enqueueResize(80, 24) {
		t.Fatal("lost acknowledgement left current geometry evidence")
	}
}

func TestResizeDeliveryAdmissionBoundAndRetirement(t *testing.T) {
	h := holderScreenFixture(t)
	h.terminal.queue = make(chan inputOperation, viewerQueueSize+1)
	for i := 0; i < viewerQueueSize; i++ {
		if !h.enqueueResize(80, 24) {
			t.Fatal("bounded fixture admission refused early")
		}
	}
	if h.enqueueResize(80, 24) || len(h.resizePending) != viewerQueueSize || len(h.terminal.queue) != viewerQueueSize {
		t.Fatal("pending resize acknowledgements were not bounded")
	}
	backing := h.resizePending
	h.retireObservation("fixture_retired")
	for _, result := range backing {
		if result != (resizeDelivery{}) {
			t.Fatal("retirement retained resize metadata")
		}
	}
	if h.resizeSequence != 0 || h.resizeLast != (resizeDelivery{}) || len(h.resizePending) != 0 || !h.resizeInvalid || h.enqueueResize(80, 24) {
		t.Fatal("retirement retained generation resize state")
	}
	h.startScreen()
	if !h.resizeInvalid {
		t.Fatal("same-generation start reopened retired resize serials")
	}
	h.resizeInvalid = false
	h.resizeSequence = ^uint64(0)
	if h.enqueueResize(80, 24) {
		t.Fatal("resize sequence exhaustion wrapped")
	}
}

func TestResizeDeliveryRefusedAdmissionDoesNotChangeGeometryOrAccounting(t *testing.T) {
	for _, mode := range []string{"full queue", "invalid dimensions", "stale worker", "missing epoch"} {
		t.Run(mode, func(t *testing.T) {
			h := holderScreenFixture(t)
			holderFrame(t, h, "")
			before := h.inputLedger.observation()
			cols, rows := uint16(90), uint16(30)
			switch mode {
			case "full queue":
				for i := 0; i < cap(h.terminal.queue); i++ {
					h.terminal.queue <- inputOperation{}
				}
			case "invalid dimensions":
				cols = 0
			case "stale worker":
				h.terminal.generation++
			case "missing epoch":
				h.epoch = 0
			}
			model, oldCols, oldRows := h.screen, h.cols, h.rows
			if h.enqueueResize(cols, rows) || h.resizeSequence != 0 || len(h.resizePending) != 0 || h.screen != model || h.cols != oldCols || h.rows != oldRows || h.inputLedger.observation() != before {
				t.Fatal("refused resize changed admission, geometry or input accounting")
			}
		})
	}
}

func TestResizeDeliveryActorLoopConsumesResultsWithoutUnboundedPending(t *testing.T) {
	h, _ := holderFixture()
	child := newFakeChild()
	child.exited = make(chan struct{})
	var exited sync.Once
	child.onSignal = func(int) error {
		exited.Do(func() { close(child.exited) })
		return nil
	}
	h.spawn = func(Declaration, []string, []string, uint64) (holderChild, error) { return child, nil }
	h.declaration.Attach.Local = "interactive"
	incarnation := h.state.Incarnation
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("fake holder did not join its workers")
		}
	})
	ask := func(request holderRequest) holderReply {
		t.Helper()
		request.reply = make(chan holderReply, 1)
		select {
		case h.requests <- request:
		case <-time.After(time.Second):
			t.Fatal("fake actor did not accept request")
		}
		select {
		case reply := <-request.reply:
			return reply
		case <-time.After(time.Second):
			t.Fatal("fake actor did not answer request")
			return holderReply{}
		}
	}
	viewer := testViewer(strings.Repeat("a", 32), false)
	attach := frame("attach")
	attach.Incarnation, attach.Cols, attach.Rows = incarnation, 80, 24
	if reply := ask(holderRequest{viewer: viewer, frame: attach}); reply.err != nil {
		t.Fatal("fake controller attachment failed")
	}
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	granted := false
	for !granted {
		select {
		case reply := <-viewer.queue:
			granted = reply.Op == "role" && !reply.ReadOnly
		case <-deadline.C:
			t.Fatal("fake controller barrier did not grant role")
		}
	}
	request := frame("resize")
	request.Cols, request.Rows = 80, 24
	until := time.Now().Add(time.Second)
	for accepted := 0; accepted < 2*viewerQueueSize; {
		reply := ask(holderRequest{op: "viewer", viewer: viewer, frame: request})
		if reply.err == nil {
			accepted++
			continue
		}
		if !errors.Is(reply.err, ErrBusy) || time.Now().After(until) {
			t.Fatal("actor did not drain bounded resize acknowledgements")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestResizeDeliveryTransferWaitsForBlockedResizeAndRevokesQueuedOne(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	child := resizeFixtureChild{newFakeChild(), func(uint16, uint16) error {
		once.Do(func() { close(entered) })
		<-release
		return nil
	}}
	terminal := newTerminalIO(context.Background(), child, 7)
	defer terminal.stop()
	terminal.epoch.Store(3)
	terminal.enqueue(inputOperation{resizeID: 1, epoch: 3, cols: 90, rows: 30})
	select {
	case <-entered:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("fake resize did not start")
	}
	terminal.enqueue(inputOperation{resizeID: 2, epoch: 3, cols: 100, rows: 40})
	terminal.epoch.Store(4)
	barrier := make(chan struct{})
	terminal.enqueue(inputOperation{barrier: barrier})
	select {
	case <-barrier:
		close(release)
		t.Fatal("controller barrier passed an in-flight resize")
	default:
	}
	close(release)
	select {
	case <-barrier:
	case <-time.After(time.Second):
		t.Fatal("controller barrier did not pass completed resize")
	}
	first, second := nextResizeDelivery(t, terminal), nextResizeDelivery(t, terminal)
	if first.ID != 1 || first.Outcome != "applied" || second.ID != 2 || second.Outcome != "revoked" {
		t.Fatal("resize outcomes lost serial order or revocation")
	}
}
