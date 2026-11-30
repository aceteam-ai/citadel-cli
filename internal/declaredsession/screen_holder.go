package declaredsession

import (
	"errors"
	"time"
)

// The holder owns these methods in its actor loop. Observation is live-only:
// screen bytes are never added to State, Hello or Event. Input intents persist
// only bounded metadata. Neither observer nor audit is wake authority.
func (h *holder) retireObservation(reason string) {
	h.retireScreen(reason)
	h.retireResize()
	h.inputLedger.close()
	h.inputLedger, h.inputChild = nil, 0
}

func (h *holder) retireScreen(reason string) {
	if h.screen != nil {
		if err := h.screen.close(); err != nil {
			reason = "retirement_failed"
		}
	}
	h.screen, h.screenChild, h.screenReason = nil, 0, reason
}

func (h *holder) startScreen() {
	if h.state.ChildGeneration == 0 || h.screenAttempt == h.state.ChildGeneration {
		return // No mid-generation reset can erase input or resize uncertainty.
	}
	h.screenAttempt = h.state.ChildGeneration
	h.retireResize()
	h.resizeInvalid = false
	h.retireScreen("child_starting")
	if h.inputChild != h.state.ChildGeneration || h.inputLedger == nil {
		h.inputLedger.close()
		h.inputLedger, h.inputChild = nil, h.state.ChildGeneration
		if h.newInput == nil {
			h.screenReason = "input_unavailable"
			return
		}
		ledger, err := h.newInput()
		if err != nil || ledger == nil || ledger.closed || ledger.failed || ledger.key == [32]byte{} {
			ledger.close()
			h.screenReason = "input_unavailable"
			return
		}
		h.inputLedger = ledger
	}
	// Native children always start at 80x24. Holder/viewer dimensions may still
	// describe the previous child, and are not initial renderer authority.
	if !oneOf(h.declaration.Harness, "claude-code", "codex", "qwen", "ace-cli") {
		h.screenReason = "unsupported_harness"
		return
	}
	if h.newScreen == nil {
		h.screenReason = "model_unavailable"
		return
	}
	model, err := h.newScreen(h.declaration.Harness, 80, 24, h.inputLedger)
	if err != nil || model == nil || model.closed || model.failed || model.inputLedger != h.inputLedger {
		// A factory may return a partial renderer on failure. Retain no renderer
		// drain/reference then; the holder still owns the generation's ledger.
		h.screen = model
		h.retireScreen("model_unavailable")
		return
	}
	h.screen, h.screenChild, h.screenReason = model, h.state.ChildGeneration, ""
}

func (h *holder) observeScreen() screenObservation {
	if h.inputLedger == nil || h.inputChild != h.state.ChildGeneration || h.child == nil || h.terminal == nil || h.terminal.deliveryLost.Load() || h.state.Phase != "running" || h.cleaning || h.quarantined || h.stopRequested || h.controlPending || h.storageFailed || h.readEOF {
		return screenObservation{InputState: "unknown"}
	}
	if h.screen == nil || h.screenChild != h.state.ChildGeneration || h.outputPending != nil || len(h.parts) != 0 {
		return h.inputLedger.observation()
	}
	if len(h.resizePending) != 0 || h.resizeInvalid || h.terminal.resizeLost.Load() {
		return h.inputLedger.observation()
	}
	return h.screen.observe()
}

func (h *holder) screenOutput(part outputPart) {
	if h.screen == nil || part.generation != h.screenChild {
		return
	}
	if err := h.screen.output(part.data); err != nil {
		h.retireScreen("output_unavailable")
	}
}

func (h *holder) recordInput(viewer *holderViewer, data []byte) error {
	if h.storageFailed || h.quarantined || h.cleaning || h.stopRequested || h.logs == nil || h.terminal == nil || h.terminal.deliveryLost.Load() {
		return ErrUnavailable
	}
	if h.inputLedger == nil || h.inputChild != h.state.ChildGeneration {
		h.retireObservation("generation_mismatch")
		return ErrUnavailable
	}
	if viewer == nil {
		h.inputLedger.failed = true
		h.retireScreen("input_unavailable")
		return ErrUnavailable
	}
	origin := inputOrigin{Source: "unknown", Epoch: h.epoch, Generation: h.state.ChildGeneration}
	if viewer.peerPID > 0 {
		origin.Source, origin.PeerPID = "local_peer", viewer.peerPID
	}
	intent, err := h.inputLedger.prepare(time.Now(), viewer.id, origin, data)
	if err != nil {
		h.retireScreen("input_unavailable")
		return ErrUnavailable
	}
	// Preserve the existing console/lifecycle record order. Contention refuses
	// this input; it never stores raw input for a later automatic retry.
	if !h.flushPending() {
		return ErrBusy
	}
	if h.storageFailed {
		return ErrUnavailable
	}
	event := Event{Kind: "input_intent", At: intent.At, Incarnation: h.state.Incarnation, ChildGeneration: h.state.ChildGeneration, ViewerID: viewer.id, Role: "controller", Input: &intent}
	err = h.logs.AppendEvent(event)
	if errors.Is(err, ErrBusy) {
		return ErrBusy // No record lock acquired, no effect, no deferred intent.
	}
	if err != nil {
		// A failed append may have partially persisted. Never replay it or reuse
		// its accounting to authorize more input after this ambiguous failure.
		h.storageFailed, h.inputLedger.failed = true, true
		h.retireScreen("input_unavailable")
		return ErrUnavailable
	}
	h.inputLedger.remember(intent)
	return nil
}

func (h *holder) screenResize(cols, rows uint16) {
	if h.screen == nil {
		return
	}
	if h.terminal != nil && h.terminal.output != nil {
		return // Pending admission hides the model until the ordered marker.
	}
	// Requested dimensions are not applied proof. Even after acknowledgement,
	// separate output reads cannot yet establish a complete ordered repaint.
	if int(cols) != h.screen.term.Width() || int(rows) != h.screen.term.Height() {
		h.retireScreen("resize_unconfirmed")
	}
}
