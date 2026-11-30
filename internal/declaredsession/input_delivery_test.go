package declaredsession

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func nextInputDelivery(t *testing.T, terminal *terminalIO) inputDelivery {
	t.Helper()
	select {
	case result := <-terminal.results:
		return result
	case <-time.After(3 * time.Second):
		t.Fatal("fake terminal write produced no metadata result")
		return inputDelivery{}
	}
}

// Only injected fake children are used; no native process, PTY or socket.
func TestInputDeliveryWorkerReportsCompletePartialAndInvalidWrites(t *testing.T) {
	for _, outcome := range []string{"applied", "partial error", "full error", "zero then applied", "invalid count", "negative count"} {
		t.Run(outcome, func(t *testing.T) {
			child := newFakeChild()
			calls := 0
			child.onWrite = func(context.Context, []byte) (int, error) {
				calls++
				switch outcome {
				case "applied":
					return 2, nil
				case "partial error":
					return 2, errors.New("untrusted fixture error text")
				case "full error":
					return 4, errors.New("untrusted fixture error text")
				case "invalid count":
					return 99, nil
				case "negative count":
					return -1, nil
				case "zero then applied":
					if calls > 1 {
						return 2, nil
					}
					return 0, nil
				default:
					return 0, nil
				}
			}
			terminal := newTerminalIO(context.Background(), child, 7)
			defer terminal.stop()
			terminal.epoch.Store(3)
			if !terminal.enqueue(inputOperation{sequence: 5, epoch: 3, data: []byte("abcd")}) {
				t.Fatal("fake queue full")
			}
			result := nextInputDelivery(t, terminal)
			if result.Sequence != 5 || result.Epoch != 3 || result.Generation != 7 || result.Length != 4 || result.At.IsZero() {
				t.Fatal("write result lost operation binding")
			}
			wantWritten, wantCalls, wantOutcome := 0, 1, "write_failed"
			switch outcome {
			case "applied":
				wantWritten, wantCalls, wantOutcome = 4, 2, "applied"
			case "partial error":
				wantWritten = 2
			case "full error":
				wantWritten = 4
			case "zero then applied":
				wantWritten, wantCalls, wantOutcome = 4, 3, "applied"
			}
			if result.Written != wantWritten || result.Outcome != wantOutcome || calls != wantCalls {
				t.Fatal("partial/failed write was reported as complete or retried")
			}
		})
	}
}

func TestInputDeliveryZeroProgressRetryRemainsCancellable(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	child := newFakeChild()
	entered := make(chan struct{})
	var once sync.Once
	child.onWrite = func(context.Context, []byte) (int, error) {
		once.Do(func() { close(entered) })
		return 0, nil // Same retry signal as the native poll adapter.
	}
	terminal := newTerminalIO(ctx, child, 1)
	defer terminal.stop()
	terminal.epoch.Store(1)
	terminal.enqueue(inputOperation{sequence: 1, epoch: 1, data: []byte("fixture")})
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("zero-progress fake writer did not run")
	}
	cancel()
	result := nextInputDelivery(t, terminal)
	if result.Outcome != "cancelled" || result.Written != 0 {
		t.Fatal("zero-progress retry ignored cancellation or invented progress")
	}
}

func TestInputDeliveryExpiredAndRevokedQueuedBatchesHaveNoWrite(t *testing.T) {
	for _, outcome := range []string{"expired", "revoked"} {
		t.Run(outcome, func(t *testing.T) {
			child := newFakeChild()
			terminal := newTerminalIO(context.Background(), child, 7)
			defer terminal.stop()
			terminal.epoch.Store(3)
			op := inputOperation{sequence: 1, epoch: 3, data: []byte("fixture"), until: time.Now().Add(time.Second)}
			if outcome == "expired" {
				op.until = time.Now().Add(-time.Second)
			} else {
				op.epoch--
			}
			terminal.queue <- op // Preserve the explicit fixture deadline.
			result := nextInputDelivery(t, terminal)
			child.mu.Lock()
			defer child.mu.Unlock()
			if result.Outcome != outcome || result.Written != 0 || len(child.writes) != 0 {
				t.Fatal("expired/revoked input was written or reported applied")
			}
		})
	}
}

func TestInputDeliveryPartialWritesStopOnRevocationCancellationAndDeadline(t *testing.T) {
	for _, outcome := range []string{"revoked", "cancelled", "expired"} {
		t.Run(outcome, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			child := newFakeChild()
			terminal := newTerminalIO(ctx, child, 7)
			defer terminal.stop()
			terminal.epoch.Store(3)
			calls := 0
			child.onWrite = func(writeCtx context.Context, _ []byte) (int, error) {
				calls++
				switch outcome {
				case "revoked":
					terminal.epoch.Store(4)
				case "cancelled":
					cancel()
				case "expired":
					<-writeCtx.Done()
				}
				return 2, nil
			}
			terminal.queue <- inputOperation{sequence: 1, epoch: 3, data: []byte("abcd"), until: time.Now().Add(time.Second)}
			result := nextInputDelivery(t, terminal)
			if result.Outcome != outcome || result.Written != 2 || result.Length != 4 || calls != 1 {
				t.Fatal("terminal continued a revoked/cancelled/expired partial write")
			}
		})
	}
}

func TestInputDeliveryFullResultQueueDoesNotBlockBarrierOrRetirement(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	terminal := &terminalIO{child: newFakeChild(), queue: make(chan inputOperation, 4), results: make(chan inputDelivery, 1), done: make(chan struct{}), cancel: cancel, generation: 1}
	terminal.epoch.Store(1)
	for sequence := uint64(1); sequence <= 3; sequence++ {
		terminal.enqueue(inputOperation{sequence: sequence, epoch: 1, data: []byte("fixture")})
	}
	barrier := make(chan struct{})
	terminal.enqueue(inputOperation{barrier: barrier})
	go terminal.run(ctx)
	defer func() {
		cancel()
		select {
		case <-terminal.done:
		case <-time.After(time.Second):
			t.Error("metadata backpressure stranded worker retirement")
		}
	}()
	select {
	case <-barrier:
	case <-time.After(time.Second):
		t.Fatal("metadata backpressure stranded the controller barrier")
	}
	if !terminal.deliveryLost.Load() || len(terminal.results) != 1 {
		t.Fatal("lost result was not bounded and marked unavailable")
	}
	if terminal.enqueue(inputOperation{sequence: 4, epoch: 1, data: []byte("later")}) {
		t.Fatal("known result loss admitted a later audited operation")
	}
	h, v, _, f := inputAuditFixture(t)
	h.terminal.deliveryLost.Store(true)
	if got := h.observeScreen(); got.InputState != "unknown" || got.Text != "" {
		t.Fatal("metadata loss left a current screen claim")
	}
	if reply := h.viewerOperation(holderRequest{viewer: v, frame: f}); !errors.Is(reply.err, ErrUnavailable) || len(h.terminal.queue) != 0 {
		t.Fatal("new input was admitted after generation result loss")
	}
}

func TestInputDeliveryHolderAuditsOutcomeWithoutInferringSubmit(t *testing.T) {
	h, v, logs, f := inputAuditFixture(t)
	terminal := newTerminalIO(context.Background(), newFakeChild(), h.state.ChildGeneration)
	defer terminal.stop()
	terminal.epoch.Store(h.epoch)
	h.terminal = terminal
	if reply := h.viewerOperation(holderRequest{viewer: v, frame: f}); reply.err != nil {
		t.Fatal("synthetic audited input refused")
	}
	before := h.inputLedger.observation()
	result := nextInputDelivery(t, terminal)
	if result.Sequence != h.inputLedger.sequence || result.Outcome != "applied" {
		t.Fatal("actor did not bind queue operation to its durable intent")
	}
	h.epoch++ // An earlier controller's result keeps its original epoch.
	logs.fail = ErrBusy
	h.recordDelivery(result)
	if len(h.inputLedger.deliveries) != 1 || len(h.eventsPending) != 1 || len(logs.events) != 1 {
		t.Fatal("outcome lost existing record backpressure semantics")
	}
	if got := h.inputLedger.observation(); got != before || got.UnconfirmedInputBytes == 0 {
		t.Fatal("complete write or Enter cleared unconfirmed input debt")
	}
	logs.fail = nil
	if !h.flushPending() || len(logs.events) != 2 || logs.events[1].Kind != "input_outcome" || logs.events[1].InputOutcome == nil || *logs.events[1].InputOutcome != result {
		t.Fatal("exact outcome was not persisted after contention")
	}
	raw, err := json.Marshal(logs.events)
	if err != nil || bytes.Contains(raw, f.Data) || strings.Contains(string(raw), "submitted") || validateEvent(logs.events[1]) != nil {
		t.Fatal("outcome contained input contents or submission claims")
	}
	history := h.inputLedger.deliveries
	ledger := h.inputLedger
	h.retireObservation("fixture_retired")
	if len(ledger.deliveries) != 0 || ledger.lastDelivery != 0 || history[0] != (inputDelivery{}) {
		t.Fatal("retired generation retained outcome metadata")
	}
}

func deliveryForIntent(intent inputMetadata) inputDelivery {
	return inputDelivery{Sequence: intent.Sequence, Epoch: intent.Origin.Epoch, Generation: intent.Origin.Generation, At: intent.At.Add(time.Second), Length: intent.Length, Written: intent.Length, Outcome: "applied"}
}

func TestInputDeliveryRefusesMisboundRepeatedOrEvictedResults(t *testing.T) {
	for _, change := range []func(*inputDelivery){
		func(r *inputDelivery) { r.Sequence++ },
		func(r *inputDelivery) { r.Epoch++ },
		func(r *inputDelivery) { r.Generation++ },
		func(r *inputDelivery) { r.Length++ },
		func(r *inputDelivery) { r.Written = -1 },
		func(r *inputDelivery) { r.Written++ },
		func(r *inputDelivery) { r.Written-- },
		func(r *inputDelivery) { r.Outcome = "submitted" },
		func(r *inputDelivery) { r.At = time.Time{} },
		func(r *inputDelivery) { r.At = r.At.Add(-2 * time.Second) },
	} {
		h, v, _, f := inputAuditFixture(t)
		if reply := h.viewerOperation(holderRequest{viewer: v, frame: f}); reply.err != nil {
			t.Fatal("positive intent control failed")
		}
		result := deliveryForIntent(h.inputLedger.history[0])
		change(&result)
		if _, err := h.inputLedger.delivery(result); err == nil || !h.inputLedger.failed || len(h.inputLedger.deliveries) != 0 {
			t.Fatal("misbound outcome updated accounting")
		}
	}
	ledger, _ := newInputLedger([32]byte{1})
	defer ledger.close()
	for range inputHistorySize + 2 {
		intent, err := ledger.inputFrom(time.Now(), strings.Repeat("a", 32), inputOrigin{Source: "unknown", Epoch: 1, Generation: 1}, []byte("fixture"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ledger.delivery(deliveryForIntent(intent)); err != nil {
			t.Fatal("bounded current outcome refused")
		}
	}
	if len(ledger.deliveries) != inputHistorySize || ledger.deliveries[0].Sequence != 3 {
		t.Fatal("outcome history exceeded its bound")
	}
	if _, err := ledger.delivery(ledger.deliveries[len(ledger.deliveries)-1]); err == nil || !ledger.failed {
		t.Fatal("duplicate outcome reused sequence")
	}
}

func TestInputDeliveryStaleGenerationAndAuditFailureHoldUnknown(t *testing.T) {
	h, v, logs, f := inputAuditFixture(t)
	if reply := h.viewerOperation(holderRequest{viewer: v, frame: f}); reply.err != nil {
		t.Fatal("positive intent control failed")
	}
	result := deliveryForIntent(h.inputLedger.history[0])
	stale := result
	stale.Generation++
	h.recordDelivery(stale)
	if h.inputLedger.failed || len(h.inputLedger.deliveries) != 0 || len(logs.events) != 1 {
		t.Fatal("stale generation changed current accounting")
	}
	logs.fail = ErrUnavailable
	h.recordDelivery(result)
	if !h.storageFailed || h.observeScreen().InputState != "unknown" || len(logs.events) != 2 || len(h.eventsPending) != 0 {
		t.Fatal("ambiguous outcome append left complete accounting or replay")
	}
	logs.fail = nil
	h.flushPending()
	if len(logs.events) != 2 {
		t.Fatal("ambiguous outcome append was replayed")
	}
}

type actorOutcomeLogs struct {
	fakeHolderLogs
	outcome chan Event
}

func (l *actorOutcomeLogs) AppendEvent(event Event) error {
	if err := validateEvent(event); err != nil {
		return err
	}
	l.events = append(l.events, event)
	if event.Kind == "input_outcome" {
		l.outcome <- event
	}
	return nil
}

func TestInputDeliveryActorLoopConsumesWorkerResult(t *testing.T) {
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
	logs := &actorOutcomeLogs{outcome: make(chan Event, 1)}
	h.logs = logs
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
	viewer.peerPID = 3017
	attach := frame("attach")
	attach.Incarnation, attach.Cols, attach.Rows = incarnation, 80, 24
	if reply := ask(holderRequest{viewer: viewer, frame: attach}); reply.err != nil {
		t.Fatal("fake controller attachment failed")
	}
	granted := false
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	for !granted {
		select {
		case reply := <-viewer.queue:
			granted = reply.Op == "role" && !reply.ReadOnly
		case <-deadline.C:
			t.Fatal("fake controller barrier did not grant role")
		}
	}
	input := frame("input")
	input.Data = []byte("private-actor-fixture\r")
	if reply := ask(holderRequest{op: "viewer", viewer: viewer, frame: input}); reply.err != nil {
		t.Fatal("fake actor input failed")
	}
	select {
	case event := <-logs.outcome:
		if event.InputOutcome == nil || event.InputOutcome.Sequence != 1 || event.InputOutcome.Outcome != "applied" || event.InputOutcome.Written != len(input.Data) || validateEvent(event) != nil {
			t.Fatal("actor loop lost or misbound worker outcome")
		}
	case <-time.After(time.Second):
		t.Fatal("actor loop did not consume terminal result")
	}
}

func TestInputDeliveryEventBindingAndEvictedIntentRefusal(t *testing.T) {
	h, v, logs, f := inputAuditFixture(t)
	if reply := h.viewerOperation(holderRequest{viewer: v, frame: f}); reply.err != nil {
		t.Fatal("positive intent control failed")
	}
	intent := h.inputLedger.history[0]
	result := deliveryForIntent(intent)
	h.recordDelivery(result)
	valid := logs.events[1]
	for _, change := range []func(*Event){
		func(e *Event) { e.Kind = "attach" },
		func(e *Event) { e.Kind = "input_intent" },
		func(e *Event) { e.InputOutcome = nil },
		func(e *Event) { e.Input = nil },
		func(e *Event) { e.At = e.At.Add(time.Second) },
		func(e *Event) { e.InputOutcome.Epoch++ },
		func(e *Event) { e.InputOutcome.Generation++ },
		func(e *Event) { e.InputOutcome.Sequence++ },
		func(e *Event) { e.InputOutcome.Written = 0 },
		func(e *Event) { e.InputOutcome.Outcome = "private error text" },
	} {
		event, metadata, outcome := valid, *valid.Input, *valid.InputOutcome
		event.Input, event.InputOutcome = &metadata, &outcome
		change(&event)
		if !errors.Is(validateEvent(event), ErrUnsafe) {
			t.Fatal("misbound or free-form outcome event accepted")
		}
	}
	ledger, _ := newInputLedger([32]byte{1})
	defer ledger.close()
	var first inputMetadata
	for range inputHistorySize + 1 {
		intent, err := ledger.inputFrom(time.Now(), strings.Repeat("a", 32), inputOrigin{Source: "unknown", Epoch: 1, Generation: 1}, []byte("fixture"))
		if err != nil {
			t.Fatal(err)
		}
		if first.Sequence == 0 {
			first = intent
		}
	}
	if _, err := ledger.delivery(deliveryForIntent(first)); err == nil || !ledger.failed || len(ledger.deliveries) != 0 {
		t.Fatal("evicted intent supported an outcome claim")
	}
}
