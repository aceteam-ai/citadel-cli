package declaredsession

import "time"

// The holder owns these methods in its actor loop. Observation is live-only:
// neither screen bytes nor model metadata are added to State, Hello or Event.
// This integration is not wake authority or the durable input audit.
func (h *holder) retireObservation(reason string) {
	h.retireScreen(reason)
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
	if h.inputLedger == nil || h.inputChild != h.state.ChildGeneration || h.child == nil || h.terminal == nil || h.state.Phase != "running" || h.cleaning || h.quarantined || h.stopRequested || h.controlPending || h.storageFailed || h.readEOF {
		return screenObservation{InputState: "unknown"}
	}
	if h.screen == nil || h.screenChild != h.state.ChildGeneration || h.outputPending != nil || len(h.parts) != 0 {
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

func (h *holder) recordInput(viewer *holderViewer, data []byte) {
	if h.inputLedger == nil {
		return
	}
	if h.inputChild != h.state.ChildGeneration {
		h.retireObservation("generation_mismatch")
		return
	}
	if viewer == nil {
		h.inputLedger.failed = true
		h.retireScreen("input_unavailable")
		return
	}
	origin := inputOrigin{Source: "unknown", Epoch: h.epoch, Generation: h.state.ChildGeneration}
	if viewer.peerPID > 0 {
		origin.Source, origin.PeerPID = "local_peer", viewer.peerPID
	}
	// Record queue admission, not proof of a human, completed terminal write or
	// submit. Revoked/expired/partially applied writes keep uncertainty until a
	// separately reviewed reconciliation path exists. Failed queue admissions
	// never call this method.
	if _, err := h.inputLedger.inputFrom(time.Now(), viewer.id, origin, data); err != nil {
		h.retireScreen("input_unavailable")
	}
}

func (h *holder) screenResize(cols, rows uint16) {
	if h.screen == nil {
		return
	}
	// The serial worker currently has no applied-resize acknowledgement. Never
	// render using requested dimensions as if the native resize succeeded.
	// Same-size repaint does not change geometry. Other admitted resizes hold
	// unknown for this generation until the acknowledgement work is complete.
	if int(cols) != h.screen.term.Width() || int(rows) != h.screen.term.Height() {
		h.retireScreen("resize_unconfirmed")
	}
}
