package seatquota

import (
	"sync"
	"testing"
	"time"
)

func nextHistorySample(previous TurnSample, delta float64) TurnSample {
	next := previous
	next.Before = previous.After
	next.StartedAt = next.Before.ObservedAt
	next.EndedAt = next.StartedAt.Add(time.Minute)
	next.After.ObservedAt = next.EndedAt
	used := *next.Before.UsedPercent + delta
	next.After.UsedPercent = &used
	return next
}

func TestTurnHistoryRetainsOnlySixteenSamples(t *testing.T) {
	first := estimateFixture()
	h, err := NewTurnHistory(first)
	if err != nil {
		t.Fatal(err)
	}
	last := first
	for i := 0; i < 15; i++ {
		last = nextHistorySample(last, 1)
		if err := h.Append(last); err != nil {
			t.Fatal(err)
		}
	}
	if got := h.Snapshot(); got.Estimate.Samples != 16 || got.Estimate.PercentPerTurn == nil || *got.Estimate.PercentPerTurn != 1.25 {
		t.Fatal("full history before eviction is wrong")
	}
	invalid := nextHistorySample(last, 1)
	invalid.After.UsedPercent = nil
	if err := h.Append(invalid); err != ErrInput {
		t.Fatal("unknown sample accepted at capacity")
	}
	if got := h.Snapshot(); got.Estimate.Samples != 16 || got.Estimate.PercentPerTurn == nil || *got.Estimate.PercentPerTurn != 1.25 {
		t.Fatal("refusal at capacity evicted accepted history")
	}
	last = nextHistorySample(last, 1)
	if err := h.Append(last); err != nil {
		t.Fatal(err)
	}
	got := h.Snapshot()
	if got.Estimate.PercentPerTurn == nil || *got.Estimate.PercentPerTurn != 1 || got.Estimate.Samples != 16 || got.Estimate.Confidence != "derived" {
		t.Fatalf("old outlier did not roll out: %+v", got)
	}
	if got.SeatRef != first.Before.SeatRef || got.Provider != first.Before.Provider || got.ModelActual != first.ModelActual || got.Window != first.Before.Window || got.WindowMinutes != first.Before.WindowMinutes || got.Scope != first.Before.Scope || !got.ResetsAt.Equal(*first.Before.ResetsAt) || !got.ObservedAt.Equal(last.After.ObservedAt) {
		t.Fatal("snapshot lost supplied binding or latest receipt")
	}
}

func TestTurnHistoryZeroDeltaDoesNotPermitTimestampReplay(t *testing.T) {
	s := estimateFixture()
	s.After.UsedPercent = s.Before.UsedPercent
	s.StartedAt, s.EndedAt, s.After.ObservedAt = s.Before.ObservedAt, s.Before.ObservedAt, s.Before.ObservedAt
	h, err := NewTurnHistory(s)
	if err != nil {
		t.Fatal(err)
	}
	if got := h.Snapshot(); got.Estimate.PercentPerTurn == nil || *got.Estimate.PercentPerTurn != 0 || got.Estimate.Samples != 1 {
		t.Fatal("explicit zero delta lost")
	}
	if err := h.Append(s); err != ErrInput {
		t.Fatal("equal receipt timestamp replayed into history")
	}
}

func TestTurnHistoryRefusesMixedOrAmbiguousSamplesAtomically(t *testing.T) {
	first := estimateFixture()
	h, err := NewTurnHistory(first)
	if err != nil {
		t.Fatal(err)
	}
	valid := nextHistorySample(first, 2)
	for name, mutate := range map[string]func(*TurnSample){
		"seat":         func(s *TurnSample) { s.Before.SeatRef = "seat-b"; s.After.SeatRef = "seat-b" },
		"provider":     func(s *TurnSample) { s.Before.Provider = "muse"; s.After.Provider = "muse" },
		"actual model": func(s *TurnSample) { s.ModelActual = "model-b" },
		"window": func(s *TurnSample) {
			s.Before.Window = "weekly"
			s.After.Window = "weekly"
			s.Before.WindowMinutes = 10080
			s.After.WindowMinutes = 10080
		},
		"reset": func(s *TurnSample) {
			reset := s.After.ResetsAt.Add(time.Hour)
			s.Before.ResetsAt = &reset
			s.After.ResetsAt = &reset
		},
		"not exclusive": func(s *TurnSample) { s.Exclusive = false },
		"missing model": func(s *TurnSample) { s.ModelActual = "" },
		"overlap":       func(s *TurnSample) { s.Before.ObservedAt = first.Before.ObservedAt },
		"unknown":       func(s *TurnSample) { s.After.UsedPercent = nil },
	} {
		t.Run(name, func(t *testing.T) {
			next := valid
			mutate(&next)
			if err := h.Append(next); err != ErrInput {
				t.Fatalf("invalid history append: %v", err)
			}
			got := h.Snapshot()
			if got.Estimate.Samples != 1 || got.Estimate.PercentPerTurn == nil || *got.Estimate.PercentPerTurn != 5 || !got.ObservedAt.Equal(first.After.ObservedAt) {
				t.Fatal("rejected input changed accepted history")
			}
		})
	}
	if err := h.Append(valid); err != nil {
		t.Fatal(err)
	}
	got := h.Snapshot()
	if got.Estimate.Samples != 2 || got.Estimate.PercentPerTurn == nil || *got.Estimate.PercentPerTurn != 3.5 {
		t.Fatal("valid append after refusals failed")
	}
	if err := h.Append(valid); err != ErrInput {
		t.Fatal("replayed bracket accepted")
	}
}

func TestTurnHistoryOwnsInputsAndSnapshotPointers(t *testing.T) {
	first := estimateFixture()
	h, err := NewTurnHistory(first)
	if err != nil {
		t.Fatal(err)
	}
	next := nextHistorySample(first, 2)
	if err := h.Append(next); err != nil {
		t.Fatal(err)
	}
	*first.Before.UsedPercent = 99
	*first.After.UsedPercent = 99
	*next.After.UsedPercent = 99
	*first.Before.ResetsAt = time.Time{}
	got := h.Snapshot()
	if got.Estimate.PercentPerTurn == nil || *got.Estimate.PercentPerTurn != 3.5 {
		t.Fatal("mutable input leaked into history")
	}
	*got.Estimate.PercentPerTurn = 99
	if again := h.Snapshot(); again.Estimate.PercentPerTurn == nil || *again.Estimate.PercentPerTurn != 3.5 {
		t.Fatal("snapshot pointer leaked into history")
	}
}

func TestTurnHistoryInvalidInitialAndZeroState(t *testing.T) {
	bad := estimateFixture()
	bad.Exclusive = false
	if h, err := NewTurnHistory(bad); h != nil || err != ErrInput {
		t.Fatal("ambiguous initial sample accepted")
	}
	for _, h := range []*TurnHistory{nil, {}} {
		if err := h.Append(estimateFixture()); err != ErrInput {
			t.Fatal("uninitialized history accepted append")
		}
		got := h.Snapshot()
		if got.Estimate.PercentPerTurn != nil || got.Estimate.Samples != 0 || got.Estimate.Confidence != "unknown" || !got.ObservedAt.IsZero() {
			t.Fatal("uninitialized history fabricated evidence")
		}
	}
}

func TestTurnHistoryConcurrentAppendAndSnapshots(t *testing.T) {
	first := estimateFixture()
	h, err := NewTurnHistory(first)
	if err != nil {
		t.Fatal(err)
	}
	next := nextHistorySample(first, 1)
	var wg sync.WaitGroup
	accepted := make(chan struct{}, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := h.Append(next); err == nil {
				accepted <- struct{}{}
			} else if err != ErrInput {
				t.Errorf("unexpected error: %v", err)
			}
			got := h.Snapshot()
			if got.Estimate.PercentPerTurn == nil {
				t.Error("concurrent snapshot lost history")
			}
		}()
	}
	wg.Wait()
	if len(accepted) != 1 || h.Snapshot().Estimate.Samples != 2 {
		t.Fatal("duplicate concurrent append changed history more than once")
	}
}
