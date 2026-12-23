package declaredsession

import "time"

// inputDelivery is a terminal worker's metadata-only result, never a client
// claim or proof of a human submit. Even a complete write keeps input debt.
type inputDelivery struct {
	Sequence   uint64    `json:"sequence"`
	Epoch      uint64    `json:"epoch"`
	Generation uint64    `json:"generation"`
	At         time.Time `json:"at"`
	Length     int       `json:"length"`
	Written    int       `json:"written"`
	Outcome    string    `json:"outcome"`
}

func (r inputDelivery) validFor(intent inputMetadata) bool {
	return r.Sequence == intent.Sequence && r.Epoch == intent.Origin.Epoch && r.Epoch != 0 && r.Generation == intent.Origin.Generation && r.Generation != 0 && !r.At.IsZero() && !r.At.Before(intent.At) && r.Length == intent.Length && r.Length > 0 && r.Length <= maxInputBytes && r.Written >= 0 && r.Written <= r.Length && oneOf(r.Outcome, "applied", "expired", "revoked", "cancelled", "write_failed") && (r.Outcome != "applied" || r.Written == r.Length)
}

func (l *inputLedger) delivery(result inputDelivery) (inputMetadata, error) {
	if l == nil || l.closed || l.failed || result.Sequence <= l.lastDelivery || (len(l.deliveries) != 0 && result.At.Before(l.deliveries[len(l.deliveries)-1].At)) {
		if l != nil {
			l.failed = true
		}
		return inputMetadata{}, errInputLedger
	}
	for _, intent := range l.history {
		if intent.Sequence != result.Sequence {
			continue
		}
		if !result.validFor(intent) {
			break
		}
		l.lastDelivery = result.Sequence
		if len(l.deliveries) == inputHistorySize {
			copy(l.deliveries, l.deliveries[1:])
			l.deliveries[len(l.deliveries)-1] = result
		} else {
			l.deliveries = append(l.deliveries, result)
		}
		// A terminal write is not evidence of a human submit. Neither partial
		// nor complete outcomes clear byte debt, draft age or controller timing.
		return intent, nil
	}
	l.failed = true // Missing/evicted intent cannot support an outcome claim.
	return inputMetadata{}, errInputLedger
}

func (h *holder) recordDelivery(result inputDelivery) {
	if result.Generation != h.state.ChildGeneration || h.inputChild != result.Generation || h.inputLedger == nil {
		return // A retired generation can never update current accounting.
	}
	if h.storageFailed || h.logs == nil || h.terminal == nil || h.terminal.generation != result.Generation || h.terminal.deliveryLost.Load() {
		h.inputLedger.failed = true
		h.retireScreen("input_unavailable")
		return
	}
	intent, err := h.inputLedger.delivery(result)
	if err != nil {
		h.retireScreen("input_unavailable")
		return
	}
	h.appendEvent(Event{Kind: "input_outcome", At: result.At, Incarnation: h.state.Incarnation, ChildGeneration: result.Generation, ViewerID: intent.Controller, Role: "controller", Input: &intent, InputOutcome: &result})
}
