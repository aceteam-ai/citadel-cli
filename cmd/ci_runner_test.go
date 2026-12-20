package cmd

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/cirunner"
	"github.com/aceteam-ai/citadel-cli/internal/status"
)

func ciJSONFieldTypes(t reflect.Type) []string {
	var out []string
	for i := 0; i < t.NumField(); i++ {
		tag := t.Field(i).Tag.Get("json")
		name := strings.Split(tag, ",")[0]
		if name == "" || name == "-" {
			continue
		}
		out = append(out, name+":"+t.Field(i).Type.String())
	}
	sort.Strings(out)
	return out
}

// TestCIShapeParity pins the heartbeat job-facts shape to the supervisor's.
// The field names are a contract with the savings ledger (aceteam#17006):
// this fails if either side renames, retypes, or adds a field alone.
func TestCIShapeParity(t *testing.T) {
	var sup []string
	for _, f := range ciJSONFieldTypes(reflect.TypeOf(cirunner.JobFacts{})) {
		if !strings.HasPrefix(f, "seq:") {
			sup = append(sup, f)
		}
	}
	hb := ciJSONFieldTypes(reflect.TypeOf(status.CIJobFacts{}))
	if strings.Join(sup, " ") != strings.Join(hb, " ") {
		t.Fatalf("job facts shape drifted:\nsupervisor %v\nheartbeat  %v", sup, hb)
	}
	want := []string{
		"arch", "conclusion", "finished_at", "job", "job_id", "job_name", "labels", "os",
		"repo", "run_attempt", "run_id", "runner_id", "runner_name", "slot_kind", "slot_memory_mb",
		"slot_vcpu", "started_at",
	}
	var names []string
	for _, f := range hb {
		names = append(names, strings.Split(f, ":")[0])
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("documented job-facts fields changed: %v", names)
	}
}

func TestCIStatusProjection(t *testing.T) {
	if ciStatusFrom(nil) != nil {
		t.Fatal("no snapshot must mean no ci block")
	}
	b, _ := json.Marshal(status.NodeStatus{})
	if strings.Contains(string(b), `"ci"`) {
		t.Fatal("the ci block must be omitted when nil")
	}
	started := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	snap := &cirunner.Snapshot{
		Role: "runner", Enabled: true, Pools: []string{"arc-runner-set"}, Site: "home", MaxJobs: 1,
		State:        cirunner.StateActive,
		Provisioning: cirunner.ProvisionState{Status: cirunner.ProvisionReady},
		Slots:        []cirunner.SlotStatus{{ID: "abcd1234", State: cirunner.SlotIdle, Kind: cirunner.SlotKindWarm, RunnerName: "r1", VCPU: 2, MemoryMB: 6144, ArmedAt: started}},
		RecentJobs: []cirunner.JobFacts{{Seq: 3, RunnerName: "r0", Repo: "aceteam-ai/aceteam", WorkflowRunID: 9,
			OS: "Linux", Arch: "X64", SlotVCPU: 2, SlotMemoryMB: 6144, SlotKind: "warm",
			StartedAt: started, FinishedAt: started.Add(time.Minute), Conclusion: "success"}},
	}
	got := ciStatusFrom(snap)
	if got.State != "active" || len(got.Slots) != 1 || len(got.RecentJobs) != 1 || got.RecentJobs[0].Repo != "aceteam-ai/aceteam" {
		t.Fatalf("projection: %+v", got)
	}
	if got.Slots[0].Kind != "container" {
		t.Fatalf("heartbeat slot kind: %q", got.Slots[0].Kind)
	}
	if got.RecentJobs[0].SlotKind != "container" {
		t.Fatalf("job slot kind: %q", got.RecentJobs[0].SlotKind)
	}
	if got.Provisioning.Status != "provisioned" {
		t.Fatalf("heartbeat provisioning: %q", got.Provisioning.Status)
	}
	snap.State = cirunner.StateRefused
	snap.Slots[0].State = cirunner.SlotDraining
	got = ciStatusFrom(snap)
	if got.State != "disabled" || got.Slots[0].State != "stopping" {
		t.Fatalf("unsupported S0 heartbeat state: %+v", got)
	}
	if got.PauseReasons != nil {
		t.Fatal("pause_reasons is reserved for S2")
	}
}

func TestRenderCIRunnerUnit(t *testing.T) {
	u := renderCIRunnerUnit(ciUnitSpec{Binary: "/usr/local/bin/citadel", CIUID: "990", CIHome: "/var/lib/citadel-ci", WorkerUser: "citadel", MaxSlots: 4})
	for _, want := range []string{
		"User=citadel-ci\n", "Group=citadel-ci\n", "SupplementaryGroups=citadel-ci-handoff\n",
		"Requires=user@990.service\n",
		"Environment=XDG_RUNTIME_DIR=/run/user/990\n",
		"ExecStartPre=+/usr/local/bin/citadel ci-runner firewall apply --ci-user citadel-ci\n",
		"ExecStart=/usr/local/bin/citadel ci-runner serve --worker-user citadel --max-slots 4\n",
		"RuntimeDirectory=citadel-ci\n",
	} {
		if !strings.Contains(u, want) {
			t.Errorf("unit missing %q", want)
		}
	}
	// Only the firewall step is privileged; the supervisor never runs as root
	// and never with a no-new-privileges setting that would break newuidmap.
	if strings.Count(u, "=+") != 1 || strings.Contains(u, "User=root") || strings.Contains(u, "NoNewPrivileges") {
		t.Fatalf("unit privilege shape wrong:\n%s", u)
	}
}

func TestCIRunnerCommandSkipsStartupHooks(t *testing.T) {
	for _, c := range []string{"provision", "serve", "status"} {
		sub, _, err := rootCmd.Find([]string{"ci-runner", c})
		if err != nil || !isCIRunnerCommand(sub) {
			t.Fatalf("%s: not exempt from startup hooks (%v)", c, err)
		}
	}
	apply, _, _ := rootCmd.Find([]string{"ci-runner", "firewall", "apply"})
	if !isCIRunnerCommand(apply) {
		t.Fatal("firewall apply must be exempt")
	}
	other, _, _ := rootCmd.Find([]string{"status"})
	if isCIRunnerCommand(other) {
		t.Fatal("unrelated command exempted")
	}
}
