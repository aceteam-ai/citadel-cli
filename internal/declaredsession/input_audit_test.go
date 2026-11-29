package declaredsession

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// Audit/actor fixtures only; no native terminal, process, socket or service.
type auditFixtureLogs struct {
	fakeHolderLogs
	before func(Event)
	fail   error
}

func (l *auditFixtureLogs) AppendEvent(event Event) error {
	if err := validateEvent(event); err != nil {
		return err
	}
	if l.before != nil {
		l.before(event)
	}
	if errors.Is(l.fail, ErrBusy) {
		return ErrBusy
	}
	// Real I/O failure may happen after a partial append. Retain the event to
	// model ambiguity; the holder must not replay or deliver the input then.
	l.events = append(l.events, event)
	return l.fail
}

func inputAuditFixture(t *testing.T) (*holder, *holderViewer, *auditFixtureLogs, wireFrame) {
	t.Helper()
	h := holderScreenFixture(t)
	v := testViewer(strings.Repeat("a", 32), false)
	v.peerPID = 3017
	h.viewers[v.id], h.controller = v, v.id
	l := &auditFixtureLogs{}
	h.logs = l
	f := frame("input")
	f.Data = []byte("private-fixture\r")
	return h, v, l, f
}

func TestInputAuditPersistsExactMetadataBeforeQueueEffect(t *testing.T) {
	h, v, logs, f := inputAuditFixture(t)
	h.consolePending = []byte("earlier-console-fixture")
	h.eventsPending = []Event{{Kind: "attach", At: time.Unix(1, 0), Incarnation: h.state.Incarnation, ViewerID: v.id, Role: "readonly"}}
	seen := false
	logs.before = func(event Event) {
		if event.Kind != "input_intent" {
			return
		}
		seen = true
		if len(h.terminal.queue) != 0 || h.inputLedger.sequence != 0 || len(h.inputLedger.history) != 0 || len(h.consolePending) != 0 || len(h.eventsPending) != 0 || string(logs.console) != "earlier-console-fixture" || len(logs.events) != 1 || logs.events[0].Kind != "attach" {
			t.Fatal("terminal/input accounting advanced before ordered durable intent")
		}
	}
	if reply := h.viewerOperation(holderRequest{viewer: v, frame: f}); reply.err != nil || !seen || len(h.terminal.queue) != 1 || len(logs.events) != 2 || len(h.inputLedger.history) != 1 {
		t.Fatal("input did not follow its exact intent")
	}
	intent := logs.events[1]
	if *intent.Input != h.inputLedger.history[0] || intent.Input.Origin.PeerPID != 3017 || intent.Input.Length != len(f.Data) || intent.Role != "controller" {
		t.Fatal("audit and actor accounting differ")
	}
	raw, err := json.Marshal(intent)
	if err != nil || bytes.Contains(raw, f.Data) || len(raw)+1 > MaxEventBytes || strings.Contains(string(raw), "delivered") || strings.Contains(string(raw), "submitted") {
		t.Fatal("intent leaks text or claims delivery/submission")
	}
	if queued := <-h.terminal.queue; !bytes.Equal(queued.data, f.Data) {
		t.Fatal("audited input changed before terminal queue")
	}
}

func TestInputAuditContentionHasNoEffectOrAutomaticReplay(t *testing.T) {
	for _, pendingConsole := range []bool{false, true} {
		t.Run(map[bool]string{false: "intent lock", true: "earlier console lock"}[pendingConsole], func(t *testing.T) {
			h, v, logs, f := inputAuditFixture(t)
			if pendingConsole {
				h.consolePending = []byte("earlier-console-fixture")
				logs.busy = true
			} else {
				logs.fail = ErrBusy
			}
			if reply := h.viewerOperation(holderRequest{viewer: v, frame: f}); !errors.Is(reply.err, ErrBusy) || len(h.terminal.queue) != 0 || h.inputLedger.sequence != 0 || h.inputLedger.inputBytes != 0 || len(logs.events) != 0 || h.storageFailed || len(h.eventsPending) != 0 {
				t.Fatal("busy audit admitted input or retained an automatic retry")
			}
			logs.busy, logs.fail = false, nil
			if !h.flushPending() || len(h.terminal.queue) != 0 || len(logs.events) != 0 {
				t.Fatal("flushing older records replayed refused input")
			}
			if reply := h.viewerOperation(holderRequest{viewer: v, frame: f}); reply.err != nil || len(h.terminal.queue) != 1 || len(logs.events) != 1 || logs.events[0].Input.Sequence != 1 {
				t.Fatal("explicit fresh input could not follow a transient refusal")
			}
		})
	}
}

func TestInputAuditAmbiguousFailureRefusesFurtherEffectsAndNeverReplays(t *testing.T) {
	h, v, logs, f := inputAuditFixture(t)
	logs.fail = ErrUnavailable
	if reply := h.viewerOperation(holderRequest{viewer: v, frame: f}); !errors.Is(reply.err, ErrUnavailable) || len(h.terminal.queue) != 0 || !h.storageFailed || !h.inputLedger.failed || h.screen != nil || len(logs.events) != 1 || h.inputLedger.sequence != 0 {
		t.Fatal("ambiguous audit failure admitted terminal input")
	}
	logs.fail = nil
	if !h.flushPending() || len(logs.events) != 1 || len(h.terminal.queue) != 0 {
		t.Fatal("ambiguous audit was automatically replayed")
	}
	for _, op := range []string{"input", "resize"} {
		f.Op = op
		f.Cols, f.Rows = 100, 40
		if reply := h.viewerOperation(holderRequest{viewer: v, frame: f}); !errors.Is(reply.err, ErrUnavailable) || len(h.terminal.queue) != 0 || len(logs.events) != 1 {
			t.Fatal("further terminal effect survived failed audit")
		}
	}
}

func TestInputAuditLaterEnqueueFailureRetainsIntentUncertainty(t *testing.T) {
	h, v, logs, f := inputAuditFixture(t)
	// The actor is currently the only producer. Inject a late queue refusal to
	// pin the conservative boundary if that implementation ever changes.
	logs.before = func(Event) {
		for len(h.terminal.queue) < cap(h.terminal.queue) {
			h.terminal.queue <- inputOperation{}
		}
	}
	if reply := h.viewerOperation(holderRequest{viewer: v, frame: f}); !errors.Is(reply.err, ErrBusy) || len(logs.events) != 1 || h.inputLedger.sequence != 1 || h.inputLedger.inputBytes != uint64(len(f.Data)) || h.observeScreen().InputState != "unknown" {
		t.Fatal("durable intent was erased or called delivered after enqueue failure")
	}
	for len(h.terminal.queue) != 0 {
		if op := <-h.terminal.queue; len(op.data) != 0 {
			t.Fatal("refused input reached queue")
		}
	}
	logs.before = nil
	if reply := h.viewerOperation(holderRequest{viewer: v, frame: f}); reply.err != nil || len(logs.events) != 2 || logs.events[1].Input.Sequence != 2 {
		t.Fatal("later explicit intent reused an already durable sequence")
	}
}

func TestInputAuditEarlierRecordFailurePreventsIntentAndEffect(t *testing.T) {
	for _, kind := range []string{"console", "event"} {
		t.Run(kind, func(t *testing.T) {
			h, v, logs, f := inputAuditFixture(t)
			if kind == "console" {
				h.consolePending = []byte("earlier-console-fixture")
				logs.failure = ErrUnavailable
			} else {
				h.eventsPending = []Event{{Kind: "attach", At: time.Unix(1, 0), Incarnation: h.state.Incarnation, ViewerID: v.id, Role: "readonly"}}
				logs.fail = ErrUnavailable
			}
			if reply := h.viewerOperation(holderRequest{viewer: v, frame: f}); !errors.Is(reply.err, ErrUnavailable) || !h.storageFailed || len(h.terminal.queue) != 0 || h.inputLedger.sequence != 0 {
				t.Fatal("earlier failed record allowed a new input intent/effect")
			}
			for _, event := range logs.events {
				if event.Kind == "input_intent" {
					t.Fatal("input intent bypassed earlier record failure")
				}
			}
		})
	}
}

func TestInputAuditPrepareDoesNotMutateBeforeDurability(t *testing.T) {
	ledger, err := newInputLedger([32]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.close()
	at := time.Unix(1, 0)
	origin := inputOrigin{Source: "unknown", Epoch: 1, Generation: 1}
	intent, err := ledger.prepare(at, strings.Repeat("a", 32), origin, []byte("fixture"))
	if err != nil || intent.Sequence != 1 || len(ledger.history) != 0 || ledger.sequence != 0 || ledger.inputBytes != 0 || !ledger.lastInput.IsZero() || !ledger.draftSince.IsZero() {
		t.Fatal("preparing metadata claimed a durable input intent")
	}
	ledger.remember(intent)
	if len(ledger.history) != 1 || ledger.history[0] != intent || ledger.sequence != 1 || ledger.inputBytes != 7 || !ledger.lastInput.Equal(at) || !ledger.draftSince.Equal(at) {
		t.Fatal("durable intent was not remembered exactly")
	}
}

func TestInputAuditRefusesMissingAccountingStaleWorkerAndFullQueue(t *testing.T) {
	for _, boundary := range []string{"missing ledger", "stale worker", "full queue", "failed ledger", "missing logs"} {
		t.Run(boundary, func(t *testing.T) {
			h, v, logs, f := inputAuditFixture(t)
			switch boundary {
			case "missing ledger":
				h.retireObservation("fixture_retired")
			case "stale worker":
				h.terminal.generation++
			case "full queue":
				for len(h.terminal.queue) < cap(h.terminal.queue) {
					h.terminal.queue <- inputOperation{}
				}
			case "failed ledger":
				h.inputLedger.failed = true
			case "missing logs":
				h.logs = nil
			}
			queued := len(h.terminal.queue)
			if reply := h.viewerOperation(holderRequest{viewer: v, frame: f}); reply.err == nil || len(h.terminal.queue) != queued || len(logs.events) != 0 {
				t.Fatal("unaccounted input reached a terminal queue")
			}
		})
	}
}

func TestInputAuditEventValidationRefusesMisboundOrFreeformMetadata(t *testing.T) {
	h, v, logs, f := inputAuditFixture(t)
	if reply := h.viewerOperation(holderRequest{viewer: v, frame: f}); reply.err != nil {
		t.Fatal("positive control refused")
	}
	valid := logs.events[0]
	if err := validateEvent(valid); err != nil {
		t.Fatal("valid exact intent rejected")
	}
	for _, change := range []func(*Event){
		func(e *Event) { e.Input = nil },
		func(e *Event) { e.Kind = "attach" },
		func(e *Event) { e.Role = "readonly" },
		func(e *Event) { e.Reason = "operator_stop" },
		func(e *Event) { e.ChildGeneration++ },
		func(e *Event) { e.ChildGeneration = 0; e.Input.Origin.Generation = 0 },
		func(e *Event) { e.ViewerID = strings.Repeat("b", 32) },
		func(e *Event) { e.At = e.At.Add(time.Second) },
		func(e *Event) { e.Input.Sequence = 0 },
		func(e *Event) { e.Input.Length = maxInputBytes + 1 },
		func(e *Event) { e.Input.Length = 0 },
		func(e *Event) { e.Input.Digest = "sha256:" + strings.Repeat("a", 64) },
		func(e *Event) { e.Input.Digest = "hmac-sha256:" + strings.Repeat("X", 64) },
		func(e *Event) { e.Input.Origin.Source = "human" },
		func(e *Event) { e.Input.Origin.Epoch = 0 },
		func(e *Event) { e.Input.Origin.PeerPID = 0 },
		func(e *Event) { e.EnvironmentHash = digest([]byte("fixture")) },
		func(e *Event) { e.ResolvedExecutable = "/bin/fixture" },
	} {
		event, input := valid, *valid.Input
		event.Input = &input
		change(&event)
		if !errors.Is(validateEvent(event), ErrUnsafe) {
			t.Fatal("invalid audit metadata accepted")
		}
	}
}
