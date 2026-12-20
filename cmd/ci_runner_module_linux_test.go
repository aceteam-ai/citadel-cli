//go:build linux

package cmd

import (
	"context"
	"errors"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/cirunner"
	"github.com/aceteam-ai/citadel-cli/internal/nodestate"
	"github.com/aceteam-ai/citadel-cli/internal/reconcile"
	fabricpb "github.com/aceteam-ai/fabric-protocol/gen/go/aceteam/fabric/v1"
)

func ciRunnerTestConfig(pool string) map[string]string {
	return map[string]string{"policy_version": "1", "policy": `{"role":"runner","enabled":true,"pools":["` + pool + `"],"max_jobs":1,"site":"test","repos":["example/project"]}`}
}

func ciTestOps(t *testing.T) *liveModuleOps {
	t.Helper()
	home := t.TempDir()
	useCmdFixtureHome(t, home)
	writeLockfile(t, nil)
	prev := ciProvisionStateFn
	ciProvisionStateFn = func() cirunner.ProvisionState { return cirunner.ProvisionState{Status: cirunner.ProvisionReady} }
	t.Cleanup(func() { ciProvisionStateFn = prev })
	o := newTestModuleOps(nil)
	// A catalog resolve for the native module would be a bug: fail loudly.
	o.resolveSource = func(catalog.Source) (*catalog.ServiceManifest, string, *catalog.ResolvedModule, error) {
		t.Fatal("the native ci-runner module must never resolve through the catalog")
		return nil, "", nil, errors.New("unreachable")
	}
	return o
}

func applyPlan(t *testing.T, o *liveModuleOps, plan reconcile.Plan) {
	t.Helper()
	for _, s := range plan.Steps {
		var err error
		switch s.Action {
		case reconcile.ActionInstall, reconcile.ActionUpdate:
			err = o.Install(context.Background(), s.Assignment)
		case reconcile.ActionUninstall:
			err = o.Uninstall(context.Background(), s.Name)
		case reconcile.ActionStart:
			err = o.Start(context.Background(), s.Name)
		case reconcile.ActionStop:
			err = o.Stop(context.Background(), s.Name)
		}
		if err != nil {
			t.Fatalf("%s %s: %v", s.Action, s.Name, err)
		}
	}
}

func plan(t *testing.T, o *liveModuleOps, desired reconcile.DesiredState) reconcile.Plan {
	t.Helper()
	actual, err := o.ListInstalled(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	p, err := reconcile.Reconcile(context.Background(), desired, actual)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCIRunnerModuleConvergesAndAbsentRemoves(t *testing.T) {
	o := ciTestOps(t)
	cfg := ciRunnerTestConfig("arc-runner-set")
	desired := reconcile.DesiredState{Revision: "1", Modules: []reconcile.ModuleAssignment{{Source: "ci-runner", Config: cfg}}}

	p := plan(t, o, desired)
	if len(p.Steps) != 1 || p.Steps[0].Action != reconcile.ActionInstall {
		t.Fatalf("first pass: %+v", p.Steps)
	}
	applyPlan(t, o, p)

	e, ok, err := ciLockEntry()
	if err != nil || !ok || e.ManagedBy != reconcile.ManagedByDesiredState || e.Source != "ci-runner" || e.Config["policy"] != cfg["policy"] {
		t.Fatalf("lock entry: %+v ok=%v err=%v", e, ok, err)
	}
	if p := plan(t, o, desired); !p.IsEmpty() {
		t.Fatalf("a converged ci-runner module must plan nothing: %+v", p.Steps)
	}

	// desired_status stopped: the role stops, the record stays.
	stopped := desired
	stopped.Modules = []reconcile.ModuleAssignment{{Source: "ci-runner", Config: cfg, DesiredStatus: reconcile.StatusStopped}}
	applyPlan(t, o, plan(t, o, stopped))
	if !ciStopped() {
		t.Fatal("stop did not mark the role stopped")
	}
	if p := plan(t, o, stopped); !p.IsEmpty() {
		t.Fatalf("stopped role not converged: %+v", p.Steps)
	}
	applyPlan(t, o, plan(t, o, desired))
	if ciStopped() {
		t.Fatal("start did not clear the stopped marker")
	}

	// A policy change is an update in place.
	changed := reconcile.DesiredState{Revision: "2", Modules: []reconcile.ModuleAssignment{{Source: "ci-runner", Config: ciRunnerTestConfig("arc-runner-medium")}}}
	p = plan(t, o, changed)
	if len(p.Steps) != 1 || p.Steps[0].Action != reconcile.ActionUpdate {
		t.Fatalf("policy change: %+v", p.Steps)
	}
	applyPlan(t, o, p)
	if p := plan(t, o, changed); !p.IsEmpty() {
		t.Fatalf("updated policy not converged: %+v", p.Steps)
	}

	// absent really removes it (it is stamped desired-state).
	absent := reconcile.DesiredState{Revision: "3", Modules: []reconcile.ModuleAssignment{{Source: "ci-runner", DesiredStatus: reconcile.StatusAbsent}}}
	p = plan(t, o, absent)
	if len(p.Steps) != 1 || p.Steps[0].Action != reconcile.ActionUninstall || p.Steps[0].Name != cirunner.ModuleName {
		t.Fatalf("absent: %+v", p.Steps)
	}
	applyPlan(t, o, p)
	if _, ok, _ := ciLockEntry(); ok {
		t.Fatal("absent left the module recorded")
	}
	if got, _ := o.ListInstalled(context.Background()); len(got) != 0 {
		t.Fatalf("removed module still listed: %+v", got)
	}
}

func TestCIRunnerModuleRejectsBadPolicy(t *testing.T) {
	o := ciTestOps(t)
	err := o.Install(context.Background(), reconcile.ModuleAssignment{Source: "ci-runner", Config: map[string]string{"pools": "a b"}})
	if err == nil {
		t.Fatal("invalid policy accepted")
	}
	if _, ok, _ := ciLockEntry(); ok {
		t.Fatal("an invalid policy was recorded")
	}
}

func TestCIRunnerModuleUnprovisionedReportsError(t *testing.T) {
	o := ciTestOps(t)
	ciProvisionStateFn = func() cirunner.ProvisionState {
		return cirunner.ProvisionState{Status: cirunner.ProvisionMissing, Command: cirunner.ProvisionCommand}
	}
	if err := o.Install(context.Background(), reconcile.ModuleAssignment{Source: "ci-runner", Config: ciRunnerTestConfig("arc-runner-set")}); err != nil {
		t.Fatalf("install records the policy even before provisioning: %v", err)
	}
	got, _ := o.ListInstalled(context.Background())
	if len(got) != 1 || got[0].Health != reconcile.HealthError || got[0].Error == "" {
		t.Fatalf("an unprovisioned node must report the module in error with the command: %+v", got)
	}
	insp := newCIAwareInspector(nil)
	if _, err := insp.Inspect(context.Background(), cirunner.ModuleName); err == nil {
		t.Fatal("node-state reporter must see the error too")
	}
	// The reconcile loop asks for a start each pass while the node waits for
	// the root step; that start must succeed quietly, not raise a pass error
	// every minute. The error stays visible as the module's health.
	desired := reconcile.DesiredState{Revision: "1", Modules: []reconcile.ModuleAssignment{{Source: "ci-runner", Config: ciRunnerTestConfig("arc-runner-set")}}}
	p := plan(t, o, desired)
	if len(p.Steps) != 1 || p.Steps[0].Action != reconcile.ActionStart {
		t.Fatalf("unprovisioned pass: %+v", p.Steps)
	}
	applyPlan(t, o, p)
}

func TestCIRunnerReservedName(t *testing.T) {
	o := ciTestOps(t)
	err := o.Install(context.Background(), reconcile.ModuleAssignment{Source: "someone/ci-runner"})
	if err == nil {
		t.Fatal("a non-native module resolving to the reserved name was installed")
	}
	if _, ok, _ := ciLockEntry(); ok {
		t.Fatal("the reserved record was written for a non-native source")
	}
}

type recordingInspector struct{ names []string }

func (r *recordingInspector) Inspect(ctx context.Context, name string) (nodestate.Observation, error) {
	r.names = append(r.names, name)
	return nodestate.Observation{Status: fabricpb.ModuleStatus_MODULE_STATUS_RUNNING}, nil
}

func TestCIAwareInspector(t *testing.T) {
	_ = ciTestOps(t)
	base := &recordingInspector{}
	insp := newCIAwareInspector(base)
	obs, err := insp.Inspect(context.Background(), cirunner.ModuleName)
	if err != nil || obs.Status != fabricpb.ModuleStatus_MODULE_STATUS_RUNNING || obs.Health != fabricpb.ModuleHealth_MODULE_HEALTH_HEALTHY {
		t.Fatalf("native module: %+v %v", obs, err)
	}
	if len(base.names) != 0 {
		t.Fatal("the native module must not be inspected as a container")
	}
	if _, err := insp.Inspect(context.Background(), "vllm"); err != nil || len(base.names) != 1 {
		t.Fatal("other modules must defer to the container inspector")
	}
}
