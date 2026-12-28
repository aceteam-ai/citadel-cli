package containersession

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
)

func TestReportStateTable(t *testing.T) {
	base := fixtureDecl(t)
	disabled := base
	disabled.Enabled = false
	rec := Observed{Exists: true, HasRecord: true}
	with := func(state string, code int) Observed {
		o := rec
		o.State, o.ExitCode = state, code
		return o
	}
	cases := []struct {
		name          string
		d             declaredsession.Declaration
		obs           Observed
		volume, sleep bool
		want          string
	}{
		{"disabled wins over a running container", disabled, with("running", 0), true, false, StateDisabled},
		{"foreign", base, Observed{Exists: true, State: "running"}, true, false, StateForeign},
		{"running", base, with("running", 0), true, false, StateAwake},
		{"running with a failed sleep", base, with("running", 0), true, true, StateAwake},
		{"sleep stopped but did not remove", base, with("exited", 137), true, true, StateSleepIncomplete},
		{"clean exit", base, with("exited", 0), true, false, StateStoppedClean},
		{"killed by reboot", base, with("exited", 137), true, false, StateInterrupted},
		{"created", base, with("created", 0), true, false, StateInterrupted},
		{"dead", base, with("dead", 0), true, false, StateInterrupted},
		{"paused", base, with("paused", 0), true, false, StateTransitional},
		{"asleep", base, Observed{}, true, false, StateAsleep},
		{"asleep with intent", base, Observed{}, true, true, StateAsleep},
		{"never started", base, Observed{}, false, false, StateNeverStarted},
	}
	for _, c := range cases {
		if got := ReportState(c.d, c.obs, c.volume, c.sleep); got != c.want {
			t.Errorf("%s: got %s want %s", c.name, got, c.want)
		}
	}
}

func TestReportFollowsWakeAndSleep(t *testing.T) {
	f := newFixture(t, false)
	f.seed(t)
	host := f.decl
	host.Name, host.Runtime = "hostlane", nil
	snap := declaredsession.Snapshot{Sessions: []declaredsession.Declaration{host, f.decl}}
	state := func() string {
		t.Helper()
		out := f.r.Report(context.Background(), snap)
		if len(out) != 1 || out[0].Name != "lane1" || out[0].Runtime != RuntimeContainer || out[0].Harness != "claude-code" {
			t.Fatalf("report = %+v", out)
		}
		return out[0].State
	}
	if got := state(); got != StateNeverStarted {
		t.Fatalf("before wake: %s", got)
	}
	if _, err := f.r.Wake(context.Background(), f.decl); err != nil {
		t.Fatal(err)
	}
	if got := state(); got != StateAwake {
		t.Fatalf("after wake: %s", got)
	}
	if err := f.r.Sleep(context.Background(), f.decl); err != nil {
		t.Fatal(err)
	}
	if got := state(); got != StateAsleep {
		t.Fatalf("after sleep: %s", got)
	}
	// Reporting never acts: no run, rm or stop beyond what Wake and Sleep did.
	n := len(f.eng.calls)
	state()
	for _, call := range f.eng.calls[n:] {
		if call[0] != "inspect" && call[0] != "volume" {
			t.Fatalf("report acted on the engine: %v", call)
		}
	}
	// An unreadable engine is never reported as an absence.
	f.eng.failInspect = true
	if got := state(); got != StateObserveFailed {
		t.Fatalf("engine failure: %s", got)
	}
}

func TestReportCarriesNoImagePathOrCredential(t *testing.T) {
	f := newFixture(t, false)
	f.seed(t)
	if _, err := f.r.Wake(context.Background(), f.decl); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(f.r.Report(context.Background(), declaredsession.Snapshot{Sessions: []declaredsession.Declaration{f.decl}}))
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{"ghcr.io", "/home/agent", "claude-oauth", oauthSecret, ghSecret, f.nodeDir, "opus"} {
		if strings.Contains(string(raw), needle) {
			t.Fatalf("report leaks %q: %s", needle, raw)
		}
	}
}
