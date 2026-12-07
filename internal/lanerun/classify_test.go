package lanerun

import (
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
)

func sigs() harnessregistry.Signals {
	obs := func(codes []int, pats ...string) harnessregistry.Signal {
		return harnessregistry.Signal{Source: harnessregistry.SourceObserved, ExitCodes: codes, StderrPatterns: pats}
	}
	return harnessregistry.Signals{
		Throttle:     obs([]int{75}, "rate limit"),
		Auth:         obs([]int{77}, "invalid credential"),
		ModelMissing: obs(nil, "no such model"),
		Crash:        obs([]int{70}),
	}
}

func TestClassifyEveryOutcomeInTheDocumentedOrder(t *testing.T) {
	ok := func(o Observation) Observation {
		o.PinnedModel = "m"
		if o.Receipts == nil && !o.ReceiptsErr {
			o.Receipts = []Receipt{{Model: "m", Status: 200}}
		}
		return o
	}
	cases := []struct {
		name string
		obs  Observation
		want Outcome
	}{
		{"success", ok(Observation{PatchNonEmpty: true, HasReport: true}), OutcomeSuccess},
		{"patch without report is still success", ok(Observation{PatchNonEmpty: true}), OutcomeSuccess},
		{"report only", ok(Observation{HasReport: true}), OutcomeReportOnly},
		{"nothing produced", ok(Observation{}), OutcomeEmpty},
		{"gate refused", ok(Observation{PatchNonEmpty: true, GateRefused: true}), OutcomeGateRefused},
		{"timeout progressing", ok(Observation{TimedOut: true, Progressing: true}), OutcomeTimeoutProgressing},
		{"timeout stalled", ok(Observation{TimedOut: true}), OutcomeTimeoutStalled},
		{"cap exceeded", ok(Observation{CapExceeded: true}), OutcomeResourceCap},
		{"cancelled", ok(Observation{Cancelled: true}), OutcomeCancelled},
		{"spawn failure", ok(Observation{SpawnFailed: true}), OutcomeCrash},
		{"containment failure", ok(Observation{ContainmentFailed: true, PatchNonEmpty: true}), OutcomeCrash},
		{"crash by exit code", ok(Observation{ExitCode: 70}), OutcomeCrash},
		{"crash by unknown exit", ok(Observation{ExitCode: 3}), OutcomeCrash},
		{"crash by signal", ok(Observation{Signaled: true}), OutcomeCrash},
		{"throttled by stderr", ok(Observation{ExitCode: 1, StderrTail: "429 rate limit hit"}), OutcomeThrottled},
		{"throttled by exit code", ok(Observation{ExitCode: 75}), OutcomeThrottled},
		{"credential by stderr", ok(Observation{ExitCode: 1, StderrTail: "invalid credential"}), OutcomeCredential},
		{"credential by exit code", ok(Observation{ExitCode: 77}), OutcomeCredential},
		{"model unavailable by stderr", ok(Observation{ExitCode: 1, StderrTail: "error: no such model x"}), OutcomeModelUnavailable},
		{"throttled by receipt", ok(Observation{ExitCode: 1, Receipts: []Receipt{{Model: "m", Status: 429}}}), OutcomeThrottled},
		{"credential by receipt", ok(Observation{ExitCode: 1, Receipts: []Receipt{{Model: "m", Status: 401}}}), OutcomeCredential},
		{"second model seen", ok(Observation{PatchNonEmpty: true, Receipts: []Receipt{{Model: "m", Status: 200}, {Model: "other", Status: 200}}}), OutcomeSecondModelSeen},
		{"no receipts for a patch", Observation{PinnedModel: "m", PatchNonEmpty: true}, OutcomeReceiptsMissing},
		{"no receipts for a report", Observation{PinnedModel: "m", HasReport: true}, OutcomeReceiptsMissing},
		{"no receipts and nothing produced", Observation{PinnedModel: "m"}, OutcomeEmpty},
		{"receipts unavailable", ok(Observation{PatchNonEmpty: true, ReceiptsErr: true}), OutcomeReceiptsMissing},
		{"setup failure", ok(Observation{SetupFailed: true, PatchNonEmpty: true}), OutcomeSetupFailed},
		{"pinned model only is fine", ok(Observation{PatchNonEmpty: true, Receipts: []Receipt{{Model: "m", Status: 200}}}), OutcomeSuccess},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Classify(sigs(), c.obs); got != c.want {
				t.Fatalf("got %s, want %s", got, c.want)
			}
		})
	}
}

func TestClassifySetupFailureYieldsToRunnerFacts(t *testing.T) {
	cases := []struct {
		name string
		obs  Observation
		want Outcome
	}{
		{"cancelled", Observation{Cancelled: true, SetupFailed: true}, OutcomeCancelled},
		{"timeout stalled", Observation{TimedOut: true, SetupFailed: true}, OutcomeTimeoutStalled},
		{"timeout progressing", Observation{TimedOut: true, Progressing: true, SetupFailed: true}, OutcomeTimeoutProgressing},
		{"cap exceeded", Observation{CapExceeded: true, SetupFailed: true}, OutcomeResourceCap},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Classify(sigs(), c.obs); got != c.want {
				t.Fatalf("got %s, want %s", got, c.want)
			}
		})
	}
}

func TestClassifyPrecedence(t *testing.T) {
	base := Observation{PinnedModel: "m", PatchNonEmpty: true, GateRefused: true,
		Receipts: []Receipt{{Model: "other", Status: 200}}}
	// Runner facts beat everything.
	o := base
	o.TimedOut, o.ExitCode, o.StderrTail = true, 75, "rate limit"
	if Classify(sigs(), o) != OutcomeTimeoutStalled {
		t.Fatal("timeout must come before registry signals")
	}
	// Registry signals beat receipts.
	o = base
	o.ExitCode, o.StderrTail = 1, "rate limit"
	o.Receipts = []Receipt{{Model: "m", Status: 401}}
	if Classify(sigs(), o) != OutcomeThrottled {
		t.Fatal("registry signal must come before receipts")
	}
	// Receipts beat the content gate.
	if Classify(sigs(), base) != OutcomeSecondModelSeen {
		t.Fatal("receipts must come before the gate")
	}
	// Within the registry, throttle is checked first.
	o = Observation{ExitCode: 1, StderrTail: "rate limit and invalid credential"}
	if Classify(sigs(), o) != OutcomeThrottled {
		t.Fatal("throttle before auth")
	}
}

func TestClassifyIgnoresVerifySignalsAndExitCodeOfSignaledRuns(t *testing.T) {
	verify := harnessregistry.Signals{
		Throttle: harnessregistry.Signal{Source: harnessregistry.Verify}, Auth: harnessregistry.Signal{Source: harnessregistry.Verify},
		ModelMissing: harnessregistry.Signal{Source: harnessregistry.Verify}, Crash: harnessregistry.Signal{Source: harnessregistry.Verify},
	}
	if got := Classify(verify, Observation{ExitCode: 75, StderrTail: "rate limit"}); got != OutcomeCrash {
		t.Fatalf("an unverified signal fired: %s", got)
	}
	if got := Classify(sigs(), Observation{Signaled: true, ExitCode: 75}); got != OutcomeCrash {
		t.Fatalf("an exit code of a signaled run was trusted: %s", got)
	}
}

func TestOutcomeClassesAndPublishability(t *testing.T) {
	all := []Outcome{OutcomeSuccess, OutcomeReportOnly, OutcomeEmpty, OutcomeGateRefused, OutcomeTimeoutProgressing,
		OutcomeTimeoutStalled, OutcomeResourceCap, OutcomeCrash, OutcomeThrottled, OutcomeModelUnavailable, OutcomeStaleBase,
		OutcomeCredential, OutcomeSecondModelSeen, OutcomeReceiptsMissing, OutcomeGatewayDown, OutcomeCancelled, OutcomeSetupFailed}
	infra := map[Outcome]bool{OutcomeCrash: true, OutcomeThrottled: true, OutcomeModelUnavailable: true, OutcomeStaleBase: true,
		OutcomeCredential: true, OutcomeSecondModelSeen: true, OutcomeReceiptsMissing: true, OutcomeGatewayDown: true, OutcomeCancelled: true, OutcomeSetupFailed: true}
	for _, o := range all {
		c := ClassOf(o)
		if infra[o] != (c == ClassInfrastructure) {
			t.Errorf("%s classed %s", o, c)
		}
		if Publishable(o) != (o == OutcomeSuccess || o == OutcomeReportOnly) {
			t.Errorf("%s publishable = %v", o, Publishable(o))
		}
	}
}
