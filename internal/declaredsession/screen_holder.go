package declaredsession

import (
	"crypto/rand"
	"time"
)

// The holder owns these methods in its actor loop. Observation is live-only:
// neither screen bytes nor model metadata are added to State, Hello or Event.
// This integration is not wake authority or the durable input audit.
func freshHolderScreen(harness string, cols, rows int) (*holderScreen, error) {
	var key [32]byte
	defer clear(key[:])
	if _, err := rand.Read(key[:]); err != nil {
		return nil, errScreenModel
	}
	return newHolderScreen(harness, cols, rows, key)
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
	model, err := h.newScreen(h.declaration.Harness, 80, 24)
	if err != nil || model == nil {
		// A factory may return a partially created model on failure. Retain no
		// drain/key even then; this is not a child/process lifecycle failure.
		h.screen = model
		h.retireScreen("model_unavailable")
		return
	}
	h.screen, h.screenChild, h.screenReason = model, h.state.ChildGeneration, ""
}

func (h *holder) observeScreen() screenObservation {
	if h.screen == nil || h.screenChild != h.state.ChildGeneration || h.child == nil || h.terminal == nil || h.state.Phase != "running" || h.cleaning || h.quarantined || h.stopRequested || h.controlPending || h.storageFailed || h.readEOF || h.outputPending != nil || len(h.parts) != 0 {
		return screenObservation{InputState: "unknown"}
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

func (h *holder) screenInput(viewer string, data []byte) {
	if h.screen == nil {
		return
	}
	if h.screenChild != h.state.ChildGeneration {
		h.retireScreen("generation_mismatch")
		return
	}
	// Record queue admission, not proof of a human, completed terminal write or
	// submit. Revoked/expired/partially applied writes keep uncertainty until a
	// separately reviewed reconciliation path exists. Failed queue admissions
	// never call this method.
	if _, err := h.screen.input(time.Now(), viewer, data); err != nil {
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
