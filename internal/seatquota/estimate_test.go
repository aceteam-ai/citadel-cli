package seatquota

import (
	"math"
	"testing"
	"time"
)

func estimateFixture() TurnSample {
	at := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	reset := at.Add(time.Hour)
	before, after := 20.0, 25.0
	a := Observation{SeatRef: "seat-a", Provider: "codex", Scope: "account", Window: "five_hour", WindowMinutes: 300, UsedPercent: &before, ResetsAt: &reset, Source: VendorPush, Confidence: "exact", ObservedAt: at}
	b := a
	b.UsedPercent = &after
	b.ObservedAt = at.Add(time.Minute)
	return TurnSample{Before: a, After: b, ModelActual: "model-a", StartedAt: at.Add(time.Second), EndedAt: at.Add(59 * time.Second), Exclusive: true}
}

func TestSeatQuotaEstimateInvalidAttributionStaysUnknown(t *testing.T) {
	cases := map[string]func(*TurnSample){
		"unknown actual model": func(s *TurnSample) { s.ModelActual = "" },
		"invalid actual model": func(s *TurnSample) { s.ModelActual = "model\nother" },
		"unknown provider":     func(s *TurnSample) { s.Before.Provider = "other"; s.After.Provider = "other" },
		"unknown scope":        func(s *TurnSample) { s.Before.Scope = "other"; s.After.Scope = "other" },
		"unknown window":       func(s *TurnSample) { s.Before.Window = "unknown"; s.After.Window = "unknown" },
		"mismatched duration":  func(s *TurnSample) { s.Before.WindowMinutes = 1; s.After.WindowMinutes = 1 },
		"unbounded duration": func(s *TurnSample) {
			s.Before.Window = "session"
			s.After.Window = "session"
			s.Before.WindowMinutes = 5256001
			s.After.WindowMinutes = 5256001
		},
		"account with model": func(s *TurnSample) { s.Before.Model = "model-a"; s.After.Model = "model-a" },
		"model bucket differs": func(s *TurnSample) {
			s.Before.Scope = "model"
			s.After.Scope = "model"
			s.Before.Model = "model-b"
			s.After.Model = "model-b"
		},
		"missing provenance":           func(s *TurnSample) { s.Before.Source = "" },
		"consumption is not allowance": func(s *TurnSample) { s.After.Source = "consumption_only" },
		"invalid receipt time": func(s *TurnSample) {
			s.Before.ObservedAt = time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC)
			s.StartedAt = s.Before.ObservedAt.Add(time.Second)
			s.EndedAt = s.StartedAt
			s.After.ObservedAt = s.EndedAt
		},
		"invalid reset time": func(s *TurnSample) {
			reset := time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
			s.Before.ResetsAt = &reset
			s.After.ResetsAt = &reset
		},
		"nan":                func(s *TurnSample) { n := math.NaN(); s.After.UsedPercent = &n },
		"absent percentage":  func(s *TurnSample) { s.Before.UsedPercent = nil },
		"derived percentage": func(s *TurnSample) { s.After.Confidence = "derived" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			s := estimateFixture()
			change(&s)
			got, err := EstimateTurns([]TurnSample{s})
			if err != nil || got.PercentPerTurn != nil || got.Samples != 0 || got.Confidence != "unknown" {
				t.Fatalf("ambiguous sample became an estimate: %+v, %v", got, err)
			}
		})
	}
}

func TestSeatQuotaEstimateConsecutiveTurns(t *testing.T) {
	first := estimateFixture()
	second := first
	second.Before = first.After
	second.After.ObservedAt = first.After.ObservedAt.Add(time.Minute)
	used := 32.0
	second.After.UsedPercent = &used
	second.StartedAt = first.After.ObservedAt.Add(time.Second)
	second.EndedAt = second.After.ObservedAt.Add(-time.Second)
	got, err := EstimateTurns([]TurnSample{first, second})
	if err != nil || got.PercentPerTurn == nil || *got.PercentPerTurn != 6 || got.Samples != 2 || got.Confidence != "derived" {
		t.Fatalf("consecutive turn estimate: %+v, %v", got, err)
	}
	for name, change := range map[string]func(*TurnSample){
		"actual model changed":  func(s *TurnSample) { s.ModelActual = "model-b" },
		"prior turn in bracket": func(s *TurnSample) { s.Before.ObservedAt = first.StartedAt },
		"overlapping turn":      func(s *TurnSample) { s.StartedAt = first.StartedAt },
		"reset epoch changed": func(s *TurnSample) {
			reset := s.After.ResetsAt.Add(time.Hour)
			s.Before.ResetsAt = &reset
			s.After.ResetsAt = &reset
		},
	} {
		t.Run(name, func(t *testing.T) {
			changed := second
			change(&changed)
			got, err := EstimateTurns([]TurnSample{first, changed})
			if err != nil || got.PercentPerTurn != nil || got.Samples != 0 || got.Confidence != "unknown" {
				t.Fatalf("incompatible history became estimate: %+v, %v", got, err)
			}
		})
	}
}

func TestSeatQuotaEstimateBoundAndExplicitZero(t *testing.T) {
	s := estimateFixture()
	s.After.UsedPercent = s.Before.UsedPercent
	got, err := EstimateTurns([]TurnSample{s})
	if err != nil || got.PercentPerTurn == nil || *got.PercentPerTurn != 0 || got.Samples != 1 {
		t.Fatal("explicit zero delta must remain an estimate")
	}
	got, err = EstimateTurns(nil)
	if err != nil || got.PercentPerTurn != nil || got.Confidence != "unknown" {
		t.Fatal("empty history must stay unknown")
	}
	if _, err := EstimateTurns(make([]TurnSample, 17)); err != ErrInput {
		t.Fatal("unbounded history accepted")
	}
}

func TestSeatQuotaEstimateSupportedDimensions(t *testing.T) {
	for _, provider := range []string{"codex", "claude", "copilot", "muse"} {
		for _, source := range []Source{VendorRead, VendorPush, "turn_side_effect", "error_message"} {
			for window, minutes := range map[string]int{"five_hour": 300, "seven_day": 10080, "weekly": 10080, "session": 1, "plan_period": 5256000, "credits": 1} {
				for _, scope := range []string{"account", "model"} {
					s := estimateFixture()
					s.Before.Provider, s.After.Provider = provider, provider
					s.Before.Source, s.After.Source = source, source
					s.Before.Window, s.After.Window = window, window
					s.Before.WindowMinutes, s.After.WindowMinutes = minutes, minutes
					s.Before.Scope, s.After.Scope = scope, scope
					if scope == "model" {
						s.Before.Model, s.After.Model = s.ModelActual, s.ModelActual
					}
					got, err := EstimateTurns([]TurnSample{s})
					if err != nil || got.PercentPerTurn == nil || *got.PercentPerTurn != 5 || got.Confidence != "derived" {
						t.Fatalf("valid %s/%s/%s/%s: %+v, %v", provider, source, window, scope, got, err)
					}
				}
			}
		}
	}
}

func TestSeatQuotaEstimateMaximumHistoryAndReceiptBoundaries(t *testing.T) {
	first := estimateFixture()
	rows := []TurnSample{first}
	for i := 1; i < 16; i++ {
		previous := rows[len(rows)-1]
		next := first
		next.Before = previous.After
		next.StartedAt = next.Before.ObservedAt
		next.EndedAt = next.StartedAt.Add(time.Minute)
		next.After.ObservedAt = next.EndedAt
		used := *next.Before.UsedPercent + 1
		next.After.UsedPercent = &used
		rows = append(rows, next)
	}
	got, err := EstimateTurns(rows)
	if err != nil || got.Samples != 16 || got.PercentPerTurn == nil || *got.PercentPerTurn != 1.25 {
		t.Fatalf("maximum valid history: %+v, %v", got, err)
	}
	// A delayed previous receipt cannot reach across the next turn's bracket.
	rows[0].After.ObservedAt = rows[1].StartedAt.Add(time.Second)
	got, err = EstimateTurns(rows)
	if err != nil || got.PercentPerTurn != nil || got.Samples != 0 {
		t.Fatal("overlapping observation envelopes accepted")
	}
	boundary := first
	boundary.StartedAt = boundary.Before.ObservedAt.Add(120 * time.Second)
	boundary.EndedAt = boundary.StartedAt.Add(time.Second)
	boundary.After.ObservedAt = boundary.EndedAt.Add(120 * time.Second)
	got, err = EstimateTurns([]TurnSample{boundary})
	if err != nil || got.PercentPerTurn == nil {
		t.Fatal("inclusive fresh bracket boundary refused")
	}
	boundary.After.ObservedAt = boundary.After.ObservedAt.Add(time.Nanosecond)
	got, err = EstimateTurns([]TurnSample{boundary})
	if err != nil || got.PercentPerTurn != nil {
		t.Fatal("stale bracket accepted")
	}
}
