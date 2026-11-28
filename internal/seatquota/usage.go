package seatquota

import (
	"regexp"
	"time"
)

var modelPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]{0,127}$`)

const maxTurnSamples = 16

// Usage is a supplied consumption projection, not an account allowance. An
// absent actual model is never replaced by a requested model or inferred Auto.
type Usage struct {
	SeatRef      string    `json:"seat_ref"`
	Provider     string    `json:"provider"`
	ModelActual  string    `json:"model_actual,omitempty"`
	InputTokens  *uint64   `json:"input_tokens"`
	OutputTokens *uint64   `json:"output_tokens"`
	Source       string    `json:"source"`
	Confidence   string    `json:"confidence"`
	ObservedAt   time.Time `json:"observed_at"`
}

func Consumption(seat, provider, actual string, input, output *uint64, at time.Time) (Usage, error) {
	if !seatPattern.MatchString(seat) || at.IsZero() || at.Year() < 1 || at.Year() > 9999 || actual != "" && !modelPattern.MatchString(actual) {
		return Usage{}, ErrInput
	}
	switch provider {
	case "codex", "claude", "copilot", "muse":
	default:
		return Usage{}, ErrInput
	}
	u := Usage{SeatRef: seat, Provider: provider, ModelActual: actual, Source: "consumption_only", Confidence: "unknown", ObservedAt: at.UTC()}
	copyCount := func(value *uint64) (*uint64, error) {
		if value == nil {
			return nil, nil
		}
		if *value > 1<<53-1 {
			return nil, ErrInput
		}
		count := *value
		return &count, nil
	}
	var err error
	u.InputTokens, err = copyCount(input)
	if err != nil {
		return Usage{}, err
	}
	u.OutputTokens, err = copyCount(output)
	if err != nil {
		return Usage{}, err
	}
	if input != nil || output != nil {
		u.Confidence = "consumption_only"
	}
	return u, nil
}

// TurnSample has caller-supplied exclusivity, actual-model and bracketing
// assertions. The collector must establish those independently; this model
// cannot do so. ModelActual is not the requested model or quota bucket label.
type TurnSample struct {
	Before, After      Observation
	ModelActual        string
	StartedAt, EndedAt time.Time
	Exclusive          bool
}
type Estimate struct {
	PercentPerTurn *float64 `json:"est_pct_per_turn"`
	Samples        int      `json:"samples"`
	Confidence     string   `json:"confidence"`
}

// EstimateTurns considers at most sixteen consecutive supplied samples of one
// seat/actual-model/window/reset epoch. It creates no history store or routing
// action. Account quota remains account-scoped; explicit ModelActual attributes
// the exclusive turn without relabelling that quota as a model allowance.
func EstimateTurns(samples []TurnSample) (Estimate, error) {
	out := Estimate{Confidence: "unknown"}
	if len(samples) > maxTurnSamples {
		return out, ErrInput
	}
	var total float64
	var previousReceipt time.Time
	var previousUsed *float64
	var baseline *Observation
	var actualModel string
	for _, sample := range samples {
		a, b := sample.Before, sample.After
		if !sample.Exclusive || !modelPattern.MatchString(sample.ModelActual) || !validReceiptTime(sample.StartedAt) || !validReceiptTime(sample.EndedAt) || sample.EndedAt.Before(sample.StartedAt) || a.ObservedAt.Before(previousReceipt) ||
			!estimateObservation(a, sample.ModelActual) || !estimateObservation(b, sample.ModelActual) ||
			!seatPattern.MatchString(a.SeatRef) || a.SeatRef != b.SeatRef || a.Provider != b.Provider || a.Scope != b.Scope || a.Model != b.Model || a.Window != b.Window || a.WindowMinutes != b.WindowMinutes ||
			a.ResetsAt == nil || b.ResetsAt == nil || !a.ResetsAt.Equal(*b.ResetsAt) || !b.ResetsAt.After(b.ObservedAt) ||
			a.ObservedAt.After(sample.StartedAt) || b.ObservedAt.Before(sample.EndedAt) || sample.StartedAt.Sub(a.ObservedAt) > 120*time.Second || b.ObservedAt.Sub(sample.EndedAt) > 120*time.Second ||
			Freshness(a, sample.StartedAt) != "fresh" || Freshness(b, b.ObservedAt) != "fresh" || *b.UsedPercent < *a.UsedPercent {
			return out, nil
		}
		if previousUsed != nil && *a.UsedPercent < *previousUsed {
			return out, nil
		}
		if baseline != nil && (sample.ModelActual != actualModel || a.SeatRef != baseline.SeatRef || a.Provider != baseline.Provider || a.Scope != baseline.Scope || a.Model != baseline.Model || a.Window != baseline.Window || a.WindowMinutes != baseline.WindowMinutes || !a.ResetsAt.Equal(*baseline.ResetsAt)) {
			return out, nil
		}
		if baseline == nil {
			copy := a
			baseline = &copy
			actualModel = sample.ModelActual
		}
		total += *b.UsedPercent - *a.UsedPercent
		previousReceipt = b.ObservedAt
		value := *b.UsedPercent
		previousUsed = &value
	}
	if len(samples) > 0 {
		mean := total / float64(len(samples))
		out.PercentPerTurn = &mean
		out.Samples = len(samples)
		out.Confidence = "derived"
	}
	return out, nil
}

// Only percentage-bearing normalized observations can support a work estimate.
// Provenance is still a caller assertion, not evidence of a vendor read.
func estimateObservation(o Observation, actual string) bool {
	if !validReceiptTime(o.ObservedAt) || o.ResetsAt == nil || !validReceiptTime(*o.ResetsAt) || o.WindowMinutes < 1 || o.WindowMinutes > 5256000 {
		return false
	}
	switch o.Provider {
	case "codex", "claude", "copilot", "muse":
	default:
		return false
	}
	switch o.Source {
	case VendorRead, VendorPush, "turn_side_effect", "error_message":
	default:
		return false
	}
	switch o.Scope {
	case "account":
		if o.Model != "" {
			return false
		}
	case "model":
		if o.Model != actual {
			return false
		}
	default:
		return false
	}
	switch o.Window {
	case "five_hour":
		return o.WindowMinutes == 300
	case "seven_day", "weekly":
		return o.WindowMinutes == 10080
	case "session", "plan_period", "credits":
		return true
	default:
		return false
	}
}
