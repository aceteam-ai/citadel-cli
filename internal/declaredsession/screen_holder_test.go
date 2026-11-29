package declaredsession

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

// Actor fixtures only: no native child, PTY, socket, service or harness.
func holderScreenFixture(t *testing.T) *holder {
	t.Helper()
	h, _ := holderFixture()
	h.declaration.Harness = "codex"
	h.child = newFakeChild()
	h.terminal = &terminalIO{queue: make(chan inputOperation, 2), generation: h.state.ChildGeneration}
	h.newScreen = func(harness string, cols, rows int, ledger *inputLedger) (*holderScreen, error) {
		return newHolderScreenWithLedger(harness, cols, rows, ledger)
	}
	h.startScreen()
	if h.screen == nil {
		t.Fatal("fixture screen unavailable")
	}
	t.Cleanup(func() { h.retireObservation("fixture_retired") })
	return h
}

func holderFrame(t *testing.T, h *holder, text string) {
	t.Helper()
	if !h.output(outputPart{generation: h.state.ChildGeneration, data: []byte(modelFrame(text))}) {
		t.Fatal("fixture output backpressured")
	}
}

func TestHolderScreenOutputIsBoundToCurrentChildAndNotPersistedAsStatus(t *testing.T) {
	h := holderScreenFixture(t)
	if !h.output(outputPart{generation: 0, data: []byte(modelFrame("stale-fixture"))}) || strings.TrimSpace(h.observeScreen().Text) != "" {
		t.Fatal("stale generation entered screen")
	}
	holderFrame(t, h, "private-screen-fixture")
	got := h.observeScreen()
	if got.InputState != "draft" || !strings.Contains(got.Text, "private-screen-fixture") {
		t.Fatal("current child did not update screen")
	}
	// Existing console bytes are unchanged. No second screen projection enters
	// State, Hello or metadata events; text requires the explicit screen read.
	if string(h.consolePending) != modelFrame("private-screen-fixture") || !h.writeState() || !h.flushPending() {
		t.Fatal("screen observer changed console/state publication")
	}
	raw, err := json.Marshal([]any{h.state, h.hello(), h.logs.(*fakeHolderLogs).events})
	if err != nil || bytes.Contains(raw, []byte("private-screen-fixture")) {
		t.Fatal("screen entered ordinary status or event metadata")
	}
}

func TestHolderScreenBackpressureDoesNotApplyADeferredChunkTwice(t *testing.T) {
	h := holderScreenFixture(t)
	holderFrame(t, h, "")
	h.consolePending = make([]byte, maxConsoleBatchBytes)
	logs := h.logs.(*fakeHolderLogs)
	logs.busy = true
	part := outputPart{generation: h.state.ChildGeneration, data: []byte(modelFrame("deferred-fixture"))}
	if h.output(part) || h.sequence != 1 || h.screen.observe().InputState != "empty" {
		t.Fatal("deferred output advanced model or stream")
	}
	h.outputPending = &part // same actor transition as run's backpressure branch
	if got := h.observeScreen(); got.InputState != "unknown" || got.Text != "" {
		t.Fatal("pending output left a current observation")
	}
	logs.busy = false
	if !h.flushPending() {
		t.Fatal("fixture records remain busy")
	}
	h.outputPending = nil
	if !h.output(part) || h.sequence != 2 || !strings.Contains(h.observeScreen().Text, "deferred-fixture") {
		t.Fatal("retried chunk missing or repeated")
	}
	if !h.flushPending() || bytes.Count(logs.console, part.data) != 1 {
		t.Fatal("observer changed durable console ordering")
	}
}

func TestHolderScreenRecordsOnlyAdmittedControllerInput(t *testing.T) {
	h := holderScreenFixture(t)
	holderFrame(t, h, "")
	viewer := testViewer(strings.Repeat("a", 32), true)
	h.viewers[viewer.id], h.controller = viewer, viewer.id
	f := frame("input")
	f.Data = []byte("private-input-fixture")
	request := holderRequest{viewer: viewer, frame: f}
	if reply := h.viewerOperation(request); !errors.Is(reply.err, ErrRole) || len(h.screen.history) != 0 {
		t.Fatal("refused readonly input entered model")
	}
	viewer.ceiling = false
	if reply := h.viewerOperation(request); reply.err != nil || len(h.screen.history) != 1 {
		t.Fatal("admitted input missing from model")
	}
	event := h.screen.history[0]
	if event.Controller != viewer.id || event.Length != len(f.Data) || event.Sequence != 1 || h.observeScreen().InputState != "unknown" {
		t.Fatal("queue admission was misattributed or inferred submission")
	}
	// Fill the remaining queue slot, then prove a rejected frame neither grows
	// accounting nor invents terminal delivery.
	h.terminal.queue <- inputOperation{}
	if reply := h.viewerOperation(request); !errors.Is(reply.err, ErrBusy) || len(h.screen.history) != 1 {
		t.Fatal("busy refusal entered model")
	}
	queued := <-h.terminal.queue
	if string(queued.data) != string(f.Data) {
		t.Fatal("model changed admitted terminal bytes")
	}
	queued.data[0] = 'X'
	if string(f.Data) != "private-input-fixture" {
		t.Fatal("terminal input aliases request data")
	}
	holderFrame(t, h, "")
	if h.observeScreen().InputState != "unknown" {
		t.Fatal("empty redraw cleared queued/partial/expired input uncertainty")
	}
	raw, err := json.Marshal(h.screen.history)
	logs := h.logs.(*fakeHolderLogs)
	if err != nil || bytes.Contains(raw, f.Data) || len(logs.events) != 1 || logs.events[0].Kind != "input_intent" || logs.events[0].Input == nil || *logs.events[0].Input != event {
		t.Fatal("input intent exposed text or differs from accounting")
	}
}

func TestHolderScreenResizeIsUnknownUntilAppliedAndRedrawVerified(t *testing.T) {
	h := holderScreenFixture(t)
	holderFrame(t, h, "")
	viewer := testViewer(strings.Repeat("a", 32), false)
	h.viewers[viewer.id], h.controller = viewer, viewer.id
	f := frame("resize")
	f.Cols, f.Rows = 80, 24
	if reply := h.viewerOperation(holderRequest{viewer: viewer, frame: f}); reply.err != nil || h.observeScreen().InputState != "unknown" {
		t.Fatal("same-size repaint was treated as acknowledged before worker result")
	}
	result := h.resizePending[0]
	result.Outcome = "applied"
	h.recordResize(result)
	if h.observeScreen().InputState != "empty" {
		t.Fatal("acknowledged same-size resize lost unchanged geometry")
	}
	f.Cols, f.Rows = 100, 40
	model := h.screen
	if reply := h.viewerOperation(holderRequest{viewer: viewer, frame: f}); reply.err != nil || h.screen != nil || h.screenReason != "resize_unconfirmed" || !model.closed {
		t.Fatal("requested resize became applied renderer geometry")
	}
	h.startScreen()
	if h.screen != nil || h.observeScreen().InputState != "unknown" {
		t.Fatal("mid-generation reinitialization cleared resize uncertainty")
	}
	if h.cols != 100 || h.rows != 40 || h.storageFailed || len(h.terminal.queue) != 2 {
		t.Fatal("observer failure changed existing terminal admission")
	}
}

func TestHolderScreenObservationRefusesEveryNoncurrentBoundary(t *testing.T) {
	for _, boundary := range []struct {
		name string
		set  func(*holder)
	}{
		{"generation", func(h *holder) { h.state.ChildGeneration++ }},
		{"missing child", func(h *holder) { h.child = nil }},
		{"missing terminal", func(h *holder) { h.terminal = nil }},
		{"phase", func(h *holder) { h.state.Phase = "restart_wait" }},
		{"cleanup", func(h *holder) { h.cleaning = true }},
		{"quarantine", func(h *holder) { h.quarantined = true }},
		{"stop", func(h *holder) { h.stopRequested = true }},
		{"controller barrier", func(h *holder) { h.controlPending = true }},
		{"storage", func(h *holder) { h.storageFailed = true }},
		{"EOF", func(h *holder) { h.readEOF = true }},
		{"pending output", func(h *holder) { h.outputPending = &outputPart{} }},
		{"queued output", func(h *holder) { h.parts <- outputPart{generation: h.state.ChildGeneration} }},
	} {
		t.Run(boundary.name, func(t *testing.T) {
			h := holderScreenFixture(t)
			holderFrame(t, h, "")
			if h.observeScreen().InputState != "empty" {
				t.Fatal("positive control missing")
			}
			boundary.set(h)
			if got := h.observeScreen(); got.InputState != "unknown" || got.Text != "" {
				t.Fatal("noncurrent observation retained screen")
			}
		})
	}
}

func TestHolderScreenFailuresRetireOnlyTheObserver(t *testing.T) {
	for _, failure := range []string{"output", "EOF", "factory", "partial factory", "unsupported harness"} {
		t.Run(failure, func(t *testing.T) {
			h := holderScreenFixture(t)
			model := h.screen
			holderFrame(t, h, "")
			switch failure {
			case "output":
				if !h.output(outputPart{generation: h.state.ChildGeneration, data: []byte("\x1b[999z")}) {
					t.Fatal("observer discarded console output")
				}
			case "EOF":
				h.output(outputPart{generation: h.state.ChildGeneration, err: io.EOF})
			case "factory", "partial factory":
				h.state.ChildGeneration++
				h.newScreen = func(string, int, int, *inputLedger) (*holderScreen, error) {
					if failure == "partial factory" {
						partial := screenFixture(t, "codex")
						return partial, errScreenModel
					}
					return nil, errScreenModel
				}
				h.startScreen()
			case "unsupported harness":
				h.state.ChildGeneration++
				h.declaration.Harness = "other"
				h.startScreen()
			}
			if h.screen != nil || h.screenReason == "" || !model.closed || model.inputLedger != nil || h.observeScreen().InputState != "unknown" {
				t.Fatal("failed observer retained current screen or drain/key")
			}
			if h.child == nil || h.terminal == nil || h.storageFailed || h.quarantined || h.state.Phase != "running" {
				t.Fatal("model failure changed child lifecycle")
			}
		})
	}
}

func TestHolderScreenRestartDoesNotReuseModelKeyOrInputDebt(t *testing.T) {
	h := holderScreenFixture(t)
	old := h.screen
	holderFrame(t, h, "old-screen-fixture")
	h.recordInput(testViewer(strings.Repeat("a", 32), false), []byte("unsubmitted-fixture"))
	key := old.key
	oldLedger := h.inputLedger
	h.startScreen()
	if h.screen != old || h.screen.inputBytes == 0 {
		t.Fatal("same-generation reset erased input debt")
	}
	h.state.ChildGeneration++
	h.startScreen()
	if h.screen == nil || h.screen == old || h.screen.key == key || !old.closed || old.inputLedger != nil || !oldLedger.closed || oldLedger.key != [32]byte{} || len(oldLedger.history) != 0 || h.screen.inputBytes != 0 || h.observeScreen().InputState != "unknown" {
		t.Fatal("new generation reused old model, key, input or layout")
	}
	if !h.output(outputPart{generation: h.state.ChildGeneration - 1, data: []byte(modelFrame("late-old-fixture"))}) || strings.TrimSpace(h.observeScreen().Text) != "" {
		t.Fatal("late retired output entered fresh model")
	}
	holderFrame(t, h, "")
	if h.observeScreen().InputState != "empty" {
		t.Fatal("fresh child output did not update fresh model")
	}
}

func TestHolderScreenCleanupRetiresEvenWhenProcessCustodyIsQuarantined(t *testing.T) {
	h := holderScreenFixture(t)
	model := h.screen
	h.quarantined = true // no native cleanup routine can run in this fixture
	h.beginCleanup(true)
	if h.screen != nil || !model.closed || h.observeScreen().InputState != "unknown" {
		t.Fatal("quarantine retained model")
	}
}

func TestHolderScreenCleanupRetiresBeforeRecordBackpressure(t *testing.T) {
	h := holderScreenFixture(t)
	model := h.screen
	holderFrame(t, h, "private-final-fixture")
	h.readEOF = true
	h.logs.(*fakeHolderLogs).busy = true
	if h.finishCleanup(cleanupResult{exit: Exit{Code: 0}}) || h.cleanupPending == nil || !h.cleaning {
		t.Fatal("fixture did not defer cleanup on busy records")
	}
	if h.screen != nil || !model.closed || model.inputLedger != nil || h.inputLedger != nil || h.observeScreen().InputState != "unknown" {
		t.Fatal("record wait retained retired child's model")
	}
}

func TestHolderScreenRunEarlyFailureRetiresObserver(t *testing.T) {
	h := holderScreenFixture(t)
	model := h.screen
	h.child = nil
	h.scope.(*fakeScope).fail = true // fails before any spawn or I/O worker
	if err := h.run(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Fatal("scope refusal did not terminate fake run")
	}
	if h.screen != nil || !model.closed || model.inputLedger != nil || h.inputLedger != nil {
		t.Fatal("early run return retained model")
	}
}

// This fake keeps the read worker parked on cancellation, not a descriptor.
type screenWaitingChild struct{ *fakeHolderChild }

func (*screenWaitingChild) Read(ctx context.Context, _ []byte) (int, error) {
	<-ctx.Done()
	return 0, errChildIO
}

func TestHolderScreenStartsAtNativeGeometryAndRetiresOnSpawnFailure(t *testing.T) {
	h, _ := holderFixture()
	h.declaration.Harness = "codex"
	h.cols, h.rows = 130, 50 // previous viewer geometry is not new-child geometry
	calls := 0
	h.newScreen = func(harness string, cols, rows int, ledger *inputLedger) (*holderScreen, error) {
		calls++
		if cols != 80 || rows != 24 {
			t.Fatal("old viewer dimensions reused for fresh native child")
		}
		return newHolderScreenWithLedger(harness, cols, rows, ledger)
	}
	h.spawn = func(Declaration, []string, []string, uint64) (holderChild, error) {
		return &screenWaitingChild{newFakeChild()}, nil
	}
	if err := h.startChild(); err != nil || calls != 1 || h.screen == nil || h.screenChild != h.state.ChildGeneration {
		t.Fatal("successful child did not start generation-bound observer")
	}
	model := h.screen
	t.Cleanup(func() {
		h.terminal.stop()
		h.readCancel()
		<-h.readDone
		h.retireObservation("fixture_retired")
	})
	holderFrame(t, h, "")
	if h.observeScreen().InputState != "empty" {
		t.Fatal("fake live child's screen missing")
	}
	// Simulate the next start's already-cleaned child without running native
	// lifecycle machinery. The old model must still be retired on nil spawn.
	h.child = nil
	h.spawn = func(Declaration, []string, []string, uint64) (holderChild, error) {
		return nil, errChildIO
	}
	if err := h.startChild(); err == nil || calls != 1 || h.screen != nil || !model.closed {
		t.Fatal("failed child start retained old model or allocated a new one")
	}
}
