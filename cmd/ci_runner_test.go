package cmd

import (
	"encoding/json"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/cirunner"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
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
		"repo", "run_attempt", "runner_id", "runner_name", "slot_kind", "slot_memory_mb",
		"slot_vcpu", "started_at", "workflow_run_id",
	}
	var names []string
	for _, f := range hb {
		names = append(names, strings.Split(f, ":")[0])
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("documented job-facts fields changed: %v", names)
	}
}

// These are the fields accepted by CiSlot and CiJobFacts in the S0 server
// model at aceteam-ai/aceteam 0f4d1b1aad128380ddc37363befc6cee5982e833.
// Check all node fields, including omitted optional fields, because S0 uses
// extra="ignore" and would silently discard an unknown heartbeat key.
func TestCIHeartbeatKeysAcceptedByServer(t *testing.T) {
	check := func(name string, typ reflect.Type, allowed string) {
		t.Helper()
		keys := make(map[string]bool)
		for _, key := range strings.Fields(allowed) {
			keys[key] = true
		}
		for _, field := range ciJSONFieldTypes(typ) {
			key := strings.SplitN(field, ":", 2)[0]
			if !keys[key] {
				t.Errorf("%s emits %q, which the S0 server ignores", name, key)
			}
		}
	}
	check("heartbeat slot", reflect.TypeOf(status.CISlot{}),
		"state id kind runner_name labels vcpu memory_mb armed_at job_name repo run_id job_id started_at")
	check("heartbeat job", reflect.TypeOf(status.CIJobFacts{}),
		"runner_id runner_name repo workflow_run_id run_attempt job job_id job_name labels os arch slot_vcpu slot_memory_mb slot_kind started_at finished_at conclusion")
}

// Source fixture: aceteam-ai/aceteam contracts/ci_runner_v1.json at
// 0f4d1b1aad128380ddc37363befc6cee5982e833. Project actual controller
// facts to heartbeat JSON and compare every key and JSON value type.
func TestCIHeartbeatSharedContractFixture(t *testing.T) {
	data, err := os.ReadFile("../internal/cirunner/ci_runner_contract_fixture.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		HeartbeatCI json.RawMessage `json:"heartbeat_ci"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	var expected status.CIStatus
	if err := json.Unmarshal(fixture.HeartbeatCI, &expected); err != nil {
		t.Fatal(err)
	}
	snap := &cirunner.Snapshot{
		Role: expected.Role, Enabled: expected.Enabled, State: expected.State,
		Pools: expected.Pools, Site: expected.Site, MaxJobs: expected.MaxJobs,
		Provisioning: cirunner.ProvisionState{Status: cirunner.ProvisionReady},
	}
	for _, slot := range expected.Slots {
		snap.Slots = append(snap.Slots, cirunner.SlotStatus{
			ID: slot.ID, State: slot.State, Kind: cirunner.SlotKindWarm,
			RunnerName: slot.RunnerName, Labels: slot.Labels,
			VCPU: slot.VCPU, MemoryMB: slot.MemoryMB, ArmedAt: slot.ArmedAt,
			StartedAt: slot.StartedAt, JobName: slot.JobName,
		})
	}
	for _, job := range expected.RecentJobs {
		snap.RecentJobs = append(snap.RecentJobs, cirunner.JobFacts{
			RunnerID: job.RunnerID, RunnerName: job.RunnerName, Repo: job.Repo,
			WorkflowRunID: job.WorkflowRunID, RunAttempt: job.RunAttempt,
			Job: job.Job, JobID: job.JobID, JobName: job.JobName, Labels: job.Labels,
			OS: job.OS, Arch: job.Arch, SlotVCPU: job.SlotVCPU,
			SlotMemoryMB: job.SlotMemoryMB, SlotKind: job.SlotKind,
			StartedAt: job.StartedAt, FinishedAt: job.FinishedAt,
			Conclusion: job.Conclusion,
		})
	}
	got, err := json.Marshal(ciStatusFrom(snap))
	if err != nil {
		t.Fatal(err)
	}
	var gotValue, wantValue any
	if err := json.Unmarshal(got, &gotValue); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(fixture.HeartbeatCI, &wantValue); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Fatalf("heartbeat contract mismatch: got %s, want %s", got, fixture.HeartbeatCI)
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
		t.Fatal("pause_reasons set without a guard pause")
	}
}

func TestCIStatusProjectionThermalPause(t *testing.T) {
	since := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	busy := since.Add(-time.Minute)
	snap := &cirunner.Snapshot{
		Role: "runner", Enabled: true, MaxJobs: 1, State: cirunner.StatePaused,
		Provisioning: cirunner.ProvisionState{Status: cirunner.ProvisionReady},
		Slots:        []cirunner.SlotStatus{{ID: "abcd1234", State: cirunner.SlotBusy, StartedAt: &busy}},
		PauseReasons: []cirunner.PauseReason{{Guard: cirunner.GuardThermal, Reading: "cpu 88C", Since: since}},
	}
	got := ciStatusFrom(snap)
	if got.State != "draining" || len(got.PauseReasons) != 1 || got.PauseReasons[0].Guard != "thermal" ||
		got.PauseReasons[0].Reading != "cpu 88C" || !got.PauseReasons[0].Since.Equal(since) {
		t.Fatalf("paused with a busy slot: %+v", got)
	}
	snap.Slots = nil
	if got := ciStatusFrom(snap); got.State != "disabled" || len(got.PauseReasons) != 1 {
		t.Fatalf("paused with no slot: %+v", got)
	}
	b, _ := json.Marshal(ciStatusFrom(snap))
	if !strings.Contains(string(b), `"pause_reasons":[{"guard":"thermal","reading":"cpu 88C","since":"2026-12-20T01:00:00Z"}]`) {
		t.Fatalf("wire: %s", b)
	}
	// The idle guard reports only that the user is there: no time at all.
	snap.PauseReasons = []cirunner.PauseReason{{Guard: cirunner.GuardOwnerActive, Reading: cirunner.OwnerReadingActive}}
	b, _ = json.Marshal(ciStatusFrom(snap))
	if !strings.Contains(string(b), `"pause_reasons":[{"guard":"owner_active","reading":"active"}]`) {
		t.Fatalf("owner_active wire: %s", b)
	}
}

func TestHottestGPUCelsius(t *testing.T) {
	if hottestGPUCelsius(nil) != nil {
		t.Fatal("no gpu must be no reading")
	}
	got := hottestGPUCelsius([]platform.GPUInfo{{Temperature: "71°C"}, {Temperature: "N/A"}, {Temperature: " 84 "}})
	if got == nil || *got != 84 {
		t.Fatalf("hottest: %v", got)
	}
}

func TestRenderCIRunnerUnit(t *testing.T) {
	u := renderCIRunnerUnit(ciUnitSpec{Binary: "/usr/local/bin/citadel", CIUID: "990", CIHome: "/var/lib/citadel-ci", WorkerUser: "citadel", MaxSlots: 1})
	for _, want := range []string{
		"User=root\n", "Group=root\n",
		"Requires=citadel-ci-firewall.service\n",
		"ExecStart=/usr/local/bin/citadel ci-runner serve --worker-user citadel --max-slots 1\n",
		"RuntimeDirectory=citadel-ci\n",
	} {
		if !strings.Contains(u, want) {
			t.Errorf("unit missing %q", want)
		}
	}
	if strings.Contains(u, "User=citadel-ci") || strings.Contains(u, "SupplementaryGroups=citadel-ci-handoff") {
		t.Fatalf("unit privilege shape wrong:\n%s", u)
	}
	f := renderCIFirewallUnit("/usr/local/bin/citadel", "990")
	for _, want := range []string{"Before=user@990.service", "RequiredBy=user@990.service", "ExecStart=/usr/local/bin/citadel ci-runner firewall apply --ci-user citadel-ci"} {
		if !strings.Contains(f, want) {
			t.Errorf("firewall unit missing %q", want)
		}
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

func TestCIRoleSupportedPlatforms(t *testing.T) {
	for goos, want := range map[string]bool{"linux": true, "windows": true, "darwin": false, "freebsd": false} {
		if got := ciRoleSupported(goos); got != want {
			t.Errorf("ciRoleSupported(%q) = %v, want %v", goos, got, want)
		}
	}
}

// TestCIFirewallApplyHostOnLinkFlag: the flag the Windows host passes through
// wsl.exe exists, is hidden, and a malformed or unprivileged set is refused
// before anything is written.
func TestCIFirewallApplyHostOnLinkFlag(t *testing.T) {
	f := ciRunnerFirewallApplyCmd.Flags().Lookup("host-onlink")
	if f == nil || !f.Hidden {
		t.Fatalf("host-onlink flag = %+v", f)
	}
	if os.Geteuid() != 0 {
		if err := setCIHostOnLink("203.0.113.0/24"); err == nil {
			t.Fatal("a non-root caller persisted host prefixes")
		}
	}
	if err := setCIHostOnLink("203.0.113.1/24"); err == nil {
		t.Fatal("an unmasked prefix was accepted")
	}
}
