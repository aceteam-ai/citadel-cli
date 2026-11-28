package seatquota

import (
	"strings"
	"sync"
	"time"
)

// TurnHistory retains at most sixteen supplied turn brackets for one
// seat/provider/actual-model/scope/window/reset epoch. It performs no I/O and
// has no production caller. It is historical work-size evidence, not current
// allowance or admission. Do not copy a TurnHistory after use.
type TurnHistory struct {
	mu      sync.Mutex
	samples []TurnSample
}

// TurnHistorySnapshot owns its estimate pointer. ObservedAt is the latest
// accepted receipt, not the time of this snapshot or a freshness assertion.
type TurnHistorySnapshot struct {
	SeatRef       string
	Provider      string
	ModelActual   string
	Window        string
	WindowMinutes int
	Scope         string
	ResetsAt      time.Time
	ObservedAt    time.Time
	Estimate      Estimate
}

// NewTurnHistory starts from one valid supplied sample. Exclusivity, actual
// model and provenance remain caller assertions. A future collector must keep
// one instance per trusted binding/epoch and bound the number of instances.
// It must not use a requested model as actual-model evidence. Start a separate
// history on reset; this constructor does not prove replenished allowance.
func NewTurnHistory(first TurnSample) (*TurnHistory, error) {
	estimate, err := EstimateTurns([]TurnSample{first})
	if err != nil || estimate.PercentPerTurn == nil {
		return nil, ErrInput
	}
	return &TurnHistory{samples: []TurnSample{copyHistorySample(first)}}, nil
}

// Append atomically accepts one ordered, compatible bracket, dropping only the
// oldest bracket at the limit. Refused input leaves the prior historical data
// and receipt time unchanged; it must not be treated as a fresh observation.
// Callers must not mutate their input concurrently with construction/Append.
func (h *TurnHistory) Append(next TurnSample) error {
	if h == nil {
		return ErrInput
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.samples) == 0 || !next.After.ObservedAt.After(h.samples[len(h.samples)-1].After.ObservedAt) {
		return ErrInput
	}
	previous := h.samples
	if len(previous) == maxTurnSamples {
		previous = previous[1:]
	}
	candidate := make([]TurnSample, len(previous)+1)
	copy(candidate, previous)
	candidate[len(previous)] = next
	estimate, err := EstimateTurns(candidate)
	if err != nil || estimate.PercentPerTurn == nil {
		return ErrInput
	}
	candidate[len(previous)] = copyHistorySample(next)
	h.samples = candidate
	return nil
}

func (h *TurnHistory) Snapshot() TurnHistorySnapshot {
	unknown := TurnHistorySnapshot{Estimate: Estimate{Confidence: "unknown"}}
	if h == nil {
		return unknown
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.samples) == 0 {
		return unknown
	}
	estimate, err := EstimateTurns(h.samples)
	if err != nil || estimate.PercentPerTurn == nil {
		return unknown
	}
	last := h.samples[len(h.samples)-1]
	return TurnHistorySnapshot{
		SeatRef: last.After.SeatRef, Provider: last.After.Provider,
		ModelActual: last.ModelActual, Window: last.After.Window,
		WindowMinutes: last.After.WindowMinutes, Scope: last.After.Scope,
		ResetsAt: *last.After.ResetsAt, ObservedAt: last.After.ObservedAt,
		Estimate: estimate,
	}
}

// Retain only estimator inputs, with private scalar pointers and bounded string
// copies. Unused vendor detail and backing buffers are not retained as history.
// EstimateTurns must validate a sample before calling this helper.
func copyHistorySample(s TurnSample) TurnSample {
	copyObservation := func(o Observation) Observation {
		used, reset := *o.UsedPercent, o.ResetsAt.UTC()
		return Observation{
			SeatRef: strings.Clone(o.SeatRef), Provider: strings.Clone(o.Provider),
			Window: strings.Clone(o.Window), WindowMinutes: o.WindowMinutes,
			Scope: strings.Clone(o.Scope), Model: strings.Clone(o.Model),
			UsedPercent: &used, ResetsAt: &reset,
			Source: Source(strings.Clone(string(o.Source))), Confidence: "exact",
			ObservedAt: o.ObservedAt.UTC(),
		}
	}
	return TurnSample{Before: copyObservation(s.Before), After: copyObservation(s.After),
		ModelActual: strings.Clone(s.ModelActual), StartedAt: s.StartedAt.UTC(), EndedAt: s.EndedAt.UTC(), Exclusive: s.Exclusive}
}
