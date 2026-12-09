package lanerun

import (
	"regexp"

	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
)

// Outcome is the closed classification of one run.
type Outcome string

const (
	OutcomeSuccess            Outcome = "success"
	OutcomeReportOnly         Outcome = "report_only"
	OutcomeEmpty              Outcome = "empty"
	OutcomeGateRefused        Outcome = "gate_refused"
	OutcomeTimeoutProgressing Outcome = "timeout_progressing"
	OutcomeTimeoutStalled     Outcome = "timeout_stalled"
	OutcomeResourceCap        Outcome = "resource_cap"
	OutcomeCrash              Outcome = "crash"
	OutcomeThrottled          Outcome = "throttled"
	OutcomeModelUnavailable   Outcome = "model_unavailable"
	OutcomeStaleBase          Outcome = "stale_base"
	OutcomeCredential         Outcome = "credential"
	OutcomeSecondModelSeen    Outcome = "second_model_seen"
	OutcomeReceiptsMissing    Outcome = "receipts_unavailable" // unreadable, or none for a run that produced content
	OutcomeGatewayDown        Outcome = "gateway_unavailable"
	OutcomeCancelled          Outcome = "cancelled"
	OutcomeSetupFailed        Outcome = "setup_failed"
)

// Class separates what the task produced from what the infrastructure did. A
// quality outcome says something about the harness and model on this task; an
// infrastructure outcome says nothing about them and the task is worth
// retrying.
type Class string

const (
	ClassSuccess        Class = "success"
	ClassQuality        Class = "quality"
	ClassInfrastructure Class = "infrastructure"
)

// ClassOf returns the class of an outcome.
func ClassOf(o Outcome) Class {
	switch o {
	case OutcomeSuccess, OutcomeReportOnly:
		return ClassSuccess
	case OutcomeEmpty, OutcomeGateRefused, OutcomeTimeoutProgressing, OutcomeTimeoutStalled, OutcomeResourceCap:
		return ClassQuality
	default:
		return ClassInfrastructure
	}
}

// Publishable is true only for a success class outcome. Everything else keeps
// its outbox for audit but is marked unpublishable.
func Publishable(o Outcome) bool { return ClassOf(o) == ClassSuccess }

// Receipt is one gateway receipt for a request the harness made: the model the
// gateway served, the HTTP status it returned and the trace id it sent upstream.
type Receipt struct {
	TraceID string
	Model   string
	Status  int
}

// Observation is everything Classify reads. It carries facts, not text from
// the harness other than the bounded stderr tail the registry patterns run on.
type Observation struct {
	Cancelled   bool
	SpawnFailed bool
	// SetupFailed means the checkout could not be read back after the run.
	SetupFailed bool
	// ContainmentFailed means a descendant of the harness could not be killed.
	ContainmentFailed bool
	TimedOut          bool
	Progressing       bool // meaningful only with TimedOut
	CapExceeded       bool
	ExitCode          int  // the process's exit code when it exited normally
	Signaled          bool // ended by a signal the runner did not send
	StderrTail        string
	ReceiptsErr       bool
	Receipts          []Receipt
	PinnedModel       string
	GateRefused       bool
	PatchNonEmpty     bool
	HasReport         bool
}

// Classify applies the documented order. First the runner's own facts (spawn,
// cancel, timeout, cap, exit status); then the registry's signals for the
// harness, only for a run that failed; then the gateway receipts; and only for
// a run that got past all of those, the content: gate, then patch and report.
func Classify(sig harnessregistry.Signals, o Observation) Outcome {
	// 1. Runner: exit status and timers.
	switch {
	case o.Cancelled:
		return OutcomeCancelled
	case o.SpawnFailed || o.ContainmentFailed:
		return OutcomeCrash
	case o.TimedOut && o.Progressing:
		return OutcomeTimeoutProgressing
	case o.TimedOut:
		return OutcomeTimeoutStalled
	case o.CapExceeded:
		return OutcomeResourceCap
	case o.SetupFailed:
		return OutcomeSetupFailed
	}
	failed := o.Signaled || o.ExitCode != 0
	// 2. Registry signals for this harness.
	if failed {
		if signalMatches(sig.Throttle, o) {
			return OutcomeThrottled
		}
		if signalMatches(sig.Auth, o) {
			return OutcomeCredential
		}
		if signalMatches(sig.ModelMissing, o) {
			return OutcomeModelUnavailable
		}
		if signalMatches(sig.Crash, o) {
			return OutcomeCrash
		}
	}
	// 3. Gateway receipts.
	if failed {
		for _, r := range o.Receipts {
			switch r.Status {
			case 429:
				return OutcomeThrottled
			case 401, 403:
				return OutcomeCredential
			}
		}
		return OutcomeCrash
	}
	// A run that produced anything must be backed by gateway receipts. None at
	// all means the harness may have talked to some other endpoint or model, so
	// the content is not publishable.
	if o.ReceiptsErr || (len(o.Receipts) == 0 && (o.PatchNonEmpty || o.HasReport)) {
		return OutcomeReceiptsMissing
	}
	for _, r := range o.Receipts {
		if r.Model != o.PinnedModel {
			return OutcomeSecondModelSeen
		}
	}
	// 4. Content.
	switch {
	case o.GateRefused:
		return OutcomeGateRefused
	case o.PatchNonEmpty:
		return OutcomeSuccess
	case o.HasReport:
		return OutcomeReportOnly
	}
	return OutcomeEmpty
}

// signalMatches reports whether a registry signal fires for a failed run: an
// observed exit code, or an observed stderr pattern that matches the tail. A
// VERIFY signal carries nothing and never fires.
func signalMatches(s harnessregistry.Signal, o Observation) bool {
	if s.Source != harnessregistry.SourceObserved {
		return false
	}
	if !o.Signaled {
		for _, c := range s.ExitCodes {
			if c == o.ExitCode {
				return true
			}
		}
	}
	for _, p := range s.StderrPatterns {
		re, err := regexp.Compile(p)
		if err == nil && re.MatchString(o.StderrTail) {
			return true
		}
	}
	return false
}
