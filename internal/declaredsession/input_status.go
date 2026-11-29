package declaredsession

import (
	"context"
	"time"
)

// InputObservation is a live, metadata-only local sample. It is never part of
// persisted State or Hello, and neither an empty layout nor a completed write
// is permission to send input. Screen text has no representation here.
type InputObservation struct {
	Incarnation           string     `json:"incarnation"`
	ChildGeneration       uint64     `json:"child_generation"`
	ObservedAt            time.Time  `json:"observed_at"`
	InputState            string     `json:"input_state"`
	DraftSince            *time.Time `json:"draft_since,omitempty"`
	LastControllerInput   *time.Time `json:"last_controller_input,omitempty"`
	UnconfirmedInputBytes uint64     `json:"unconfirmed_input_bytes"`
}

func (o InputObservation) valid(incarnation string, generation uint64, now time.Time) bool {
	if !validIncarnation(o.Incarnation) || o.Incarnation != incarnation || generation == 0 || o.ChildGeneration != generation || o.ObservedAt.IsZero() || o.ObservedAt.After(now) || now.Sub(o.ObservedAt) > operationWait || !oneOf(o.InputState, "unknown", "empty", "draft") {
		return false
	}
	if o.LastControllerInput != nil && (o.LastControllerInput.IsZero() || o.LastControllerInput.After(o.ObservedAt)) {
		return false
	}
	if o.DraftSince != nil && (o.DraftSince.IsZero() || o.LastControllerInput == nil || o.DraftSince.After(*o.LastControllerInput) || o.UnconfirmedInputBytes == 0) {
		return false
	}
	return (o.UnconfirmedInputBytes == 0 || (o.DraftSince != nil && o.LastControllerInput != nil)) && (o.InputState != "empty" || o.UnconfirmedInputBytes == 0)
}

func (h *holder) inputStatus() InputObservation {
	now := time.Now().UTC()
	return h.inputObservation(now, h.observeScreen())
}

func (h *holder) inputObservation(now time.Time, observation screenObservation) InputObservation {
	result := InputObservation{Incarnation: h.state.Incarnation, ChildGeneration: h.state.ChildGeneration, ObservedAt: now, InputState: "unknown"}
	result.InputState, result.UnconfirmedInputBytes = observation.InputState, observation.UnconfirmedInputBytes
	if !observation.DraftSince.IsZero() {
		at := observation.DraftSince
		result.DraftSince = &at
	}
	if !observation.LastControllerInput.IsZero() {
		at := observation.LastControllerInput
		result.LastControllerInput = &at
	}
	if !result.valid(h.state.Incarnation, h.state.ChildGeneration, now) {
		return InputObservation{Incarnation: h.state.Incarnation, ChildGeneration: h.state.ChildGeneration, ObservedAt: now, InputState: "unknown"}
	}
	return result
}

func (c *Client) InputStatus(ctx context.Context) (InputObservation, error) {
	request := frame("input_status")
	request.Incarnation = c.hello.Incarnation
	reply, err := c.request(ctx, request)
	if err != nil || reply.Op != "input_status" || reply.InputObservation == nil || reply.ScreenSnapshot != nil || reply.State != nil || reply.Hello != nil || reply.Incarnation != "" || reply.ReadOnly || reply.TakeControl || reply.Cols != 0 || reply.Rows != 0 || len(reply.Data) != 0 || reply.Reason != "" || reply.Sequence != 0 || !reply.InputObservation.valid(c.hello.Incarnation, c.hello.ChildGeneration, time.Now()) {
		return InputObservation{}, ErrProtocol
	}
	return *reply.InputObservation, nil
}

// Only the explicit read-only status path opts into the optional operation.
// Lifecycle/readiness paths retain their original v2 message exchange. An old
// holder may close on the new operation; this connection is not reused then.
func projectInputStatus(ctx context.Context, result *ManagedStatus, declaration Declaration, peer managerPeer) {
	result.InputState = "unknown"
	result.DraftSince, result.LastControllerInput, result.InputObservedAt = nil, nil, nil
	result.UnconfirmedInputBytes = 0
	reader, ok := peer.(interface {
		InputStatus(context.Context) (InputObservation, error)
	})
	if !ok || result.Classification != "running" || !oneOf(declaration.Attach.Local, "interactive", "readonly") {
		return
	}
	probeCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	observation, err := reader.InputStatus(probeCtx)
	if err != nil || !observation.valid(result.State.Incarnation, result.State.ChildGeneration, time.Now()) {
		return // Optional evidence is unavailable, not a holder-liveness failure.
	}
	result.InputState, result.DraftSince = observation.InputState, observation.DraftSince
	result.LastControllerInput, result.UnconfirmedInputBytes = observation.LastControllerInput, observation.UnconfirmedInputBytes
	result.InputObservedAt = &observation.ObservedAt
}
