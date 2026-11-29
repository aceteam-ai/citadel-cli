package declaredsession

import "context"

// Resize acknowledgements are bounded worker metadata, not repaint or input
// submission evidence. No adapter error or terminal content enters this value.
type resizeDelivery struct {
	ID, Epoch, Generation uint64
	Cols, Rows            uint16
	Outcome               string
}

func (t *terminalIO) applyResize(ctx context.Context, op inputOperation) {
	result := resizeDelivery{ID: op.resizeID, Epoch: op.epoch, Generation: t.generation, Cols: op.cols, Rows: op.rows}
	result.Outcome = t.inputStopReason(ctx, op)
	if result.Outcome == "" {
		result.Outcome = "applied"
		if err := t.child.Resize(op.cols, op.rows); err != nil {
			result.Outcome = "resize_failed"
		}
	}
	if op.resizeID == 0 {
		return // Legacy synthetic operations carry no holder acknowledgement.
	}
	select {
	case t.resizes <- result:
	default:
		// Never block the next controller barrier or cleanup on observation.
		t.resizeLost.Store(true)
	}
}

func (h *holder) enqueueResize(cols, rows uint16) bool {
	if !validDimensions(cols, rows) || h.epoch == 0 || h.terminal == nil || h.terminal.generation != h.state.ChildGeneration || h.terminal.resizeLost.Load() || h.resizeInvalid || len(h.resizePending) >= viewerQueueSize || h.resizeSequence == ^uint64(0) {
		return false
	}
	id := h.resizeSequence + 1
	if !h.terminal.enqueue(inputOperation{resizeID: id, epoch: h.epoch, cols: cols, rows: rows}) {
		return false
	}
	h.resizeSequence = id
	h.resizePending = append(h.resizePending, resizeDelivery{ID: id, Epoch: h.epoch, Generation: h.state.ChildGeneration, Cols: cols, Rows: rows})
	h.screenResize(cols, rows)
	h.cols, h.rows = cols, rows // Requested dimensions, not applied proof.
	return true
}

func (h *holder) recordResize(result resizeDelivery) {
	if result.Generation != h.state.ChildGeneration {
		return // Retired worker acknowledgements cannot change a new observer.
	}
	if h.terminal == nil || h.terminal.generation != result.Generation || h.terminal.resizeLost.Load() || len(h.resizePending) == 0 || h.resizeInvalid {
		h.resizeInvalid = true
		h.retireScreen("resize_result_invalid")
		return
	}
	want := h.resizePending[0]
	if result.ID != want.ID || result.Epoch != want.Epoch || result.Generation != want.Generation || result.Cols != want.Cols || result.Rows != want.Rows || !oneOf(result.Outcome, "applied", "resize_failed", "expired", "revoked", "cancelled") {
		h.resizeInvalid = true
		h.retireScreen("resize_result_invalid")
		return
	}
	copy(h.resizePending, h.resizePending[1:])
	h.resizePending[len(h.resizePending)-1] = resizeDelivery{}
	h.resizePending = h.resizePending[:len(h.resizePending)-1]
	h.resizeLast = result
	if result.Outcome != "applied" {
		h.retireScreen("resize_failed")
	} else if h.screenReason == "resize_unconfirmed" {
		// Separate read/output workers do not yet prove repaint ordering. Even a
		// successful native resize must not reconstruct a same-generation model.
		h.screenReason = "resize_redraw_unverified"
	}
}

func (h *holder) retireResize() {
	clear(h.resizePending)
	h.resizePending = nil
	// A retired observer cannot reuse serials while its old worker may still
	// return results. Only startScreen for a new child generation reopens this.
	h.resizeSequence, h.resizeLast, h.resizeInvalid = 0, resizeDelivery{}, true
}
