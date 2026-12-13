package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/proxmox"
)

// fakeInstanceProvider records calls and returns canned results.
type fakeInstanceProvider struct {
	calls     []string
	failWith  error
	statusRes *proxmox.InstanceStatus
	// lastRef is the InstanceRef of the most recent lifecycle call, so tests
	// can assert what identity the handler bound to the call.
	lastRef proxmox.InstanceRef
}

func (f *fakeInstanceProvider) Provision(ctx context.Context, req proxmox.ProvisionRequest) (*proxmox.ProvisionResult, error) {
	f.calls = append(f.calls, "provision:"+req.InstanceID)
	if f.failWith != nil {
		return nil, f.failWith
	}
	return &proxmox.ProvisionResult{VMID: 105, PVENode: "pve1", Name: "test", Cores: 2, MemoryMB: 4096, DiskGB: 40, Pool: "aceteam-org-x"}, nil
}

func (f *fakeInstanceProvider) Start(ctx context.Context, ref proxmox.InstanceRef, instanceID string) error {
	f.calls = append(f.calls, fmt.Sprintf("start:%d:%s", ref.VMID, instanceID))
	return f.failWith
}

func (f *fakeInstanceProvider) Stop(ctx context.Context, ref proxmox.InstanceRef, instanceID string) error {
	f.calls = append(f.calls, fmt.Sprintf("stop:%d:%s", ref.VMID, instanceID))
	return f.failWith
}

func (f *fakeInstanceProvider) Suspend(ctx context.Context, ref proxmox.InstanceRef, toDisk bool) error {
	f.calls = append(f.calls, fmt.Sprintf("suspend:%d:%t", ref.VMID, toDisk))
	f.lastRef = ref
	return f.failWith
}

func (f *fakeInstanceProvider) Resume(ctx context.Context, ref proxmox.InstanceRef) error {
	f.calls = append(f.calls, fmt.Sprintf("resume:%d", ref.VMID))
	f.lastRef = ref
	return f.failWith
}

func (f *fakeInstanceProvider) Snapshot(ctx context.Context, ref proxmox.InstanceRef) (*proxmox.InstanceSnapshot, error) {
	f.calls = append(f.calls, fmt.Sprintf("snapshot:%d", ref.VMID))
	f.lastRef = ref
	if f.failWith != nil {
		return nil, f.failWith
	}
	// Snapshot forks: the returned VMID is the NEW template clone, not the source.
	return &proxmox.InstanceSnapshot{VMID: ref.VMID + 1, PVENode: "pve1", Template: true, Status: "stopped"}, nil
}

func (f *fakeInstanceProvider) Destroy(ctx context.Context, ref proxmox.InstanceRef, instanceID string) error {
	f.calls = append(f.calls, fmt.Sprintf("destroy:%d:%s", ref.VMID, instanceID))
	return f.failWith
}

func (f *fakeInstanceProvider) Status(ctx context.Context, ref proxmox.InstanceRef) (*proxmox.InstanceStatus, error) {
	f.calls = append(f.calls, fmt.Sprintf("status:%d", ref.VMID))
	if f.failWith != nil {
		return nil, f.failWith
	}
	if f.statusRes != nil {
		return f.statusRes, nil
	}
	return &proxmox.InstanceStatus{VMID: ref.VMID, Status: "running", UptimeSeconds: 42}, nil
}

// perNodeQueue is declared in agent_update_test.go.
const (
	hypervisorQueue = "jobs:v1:tag:hypervisor:proxmox"
	orgPoolQueue    = "jobs:v1:shell:org_abc"
)

func newTestInstanceHandler(fake *fakeInstanceProvider, providerErr error) *InstanceHandler {
	return NewInstanceHandler(InstanceHandlerConfig{
		Provider: func() (InstanceProvider, error) {
			if providerErr != nil {
				return nil, providerErr
			}
			return fake, nil
		},
		NodeID: "1008",
	})
}

func instanceJob(jobType, queue string, payload map[string]any) *Job {
	return &Job{ID: "job-1", Type: jobType, Payload: payload, SourceQueue: queue}
}

func TestInstanceHandlerCanHandle(t *testing.T) {
	h := newTestInstanceHandler(&fakeInstanceProvider{}, nil)
	for _, jt := range []string{
		JobTypeInstanceProvision, JobTypeInstanceStart, JobTypeInstanceStop,
		JobTypeInstanceSuspend, JobTypeInstanceResume, JobTypeInstanceSnapshot,
		JobTypeInstanceDestroy, JobTypeInstanceStatus,
	} {
		if !h.CanHandle(jt) {
			t.Errorf("expected CanHandle(%s)", jt)
		}
	}
	if h.CanHandle(JobTypeShellCommand) || h.CanHandle(JobTypeInstanceMessage) {
		t.Error("must not handle unrelated job types (INSTANCE_MESSAGE is the agent-instance family)")
	}
}

func TestInstanceHandlerRefusesOrgPoolQueue(t *testing.T) {
	fake := &fakeInstanceProvider{}
	h := newTestInstanceHandler(fake, nil)
	res, err := h.Execute(context.Background(), instanceJob(JobTypeInstanceProvision, orgPoolQueue, map[string]any{
		"instance_id": "i-1",
	}), &NoOpStreamWriter{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.Status != JobStatusFailure {
		t.Fatalf("expected failure, got %s", res.Status)
	}
	if len(fake.calls) != 0 {
		t.Error("provider must not be invoked for a refused queue")
	}
}

func TestInstanceHandlerAcceptsHypervisorAndPerNodeQueues(t *testing.T) {
	for _, q := range []string{hypervisorQueue, hypervisorQueue + "_dev", perNodeQueue} {
		fake := &fakeInstanceProvider{}
		h := newTestInstanceHandler(fake, nil)
		res, err := h.Execute(context.Background(), instanceJob(JobTypeInstanceStatus, q, map[string]any{
			"instance_id": "i-1", "vmid": 105,
		}), &NoOpStreamWriter{})
		if err != nil {
			t.Fatalf("Execute(%s): %v", q, err)
		}
		if res.Status != JobStatusSuccess {
			t.Fatalf("queue %s: expected success, got %s (%v)", q, res.Status, res.Error)
		}
	}
}

func TestInstanceHandlerProvision(t *testing.T) {
	fake := &fakeInstanceProvider{}
	h := newTestInstanceHandler(fake, nil)
	res, err := h.Execute(context.Background(), instanceJob(JobTypeInstanceProvision, hypervisorQueue, map[string]any{
		"instance_id":   "i-1",
		"name":          "box",
		"instance_type": "medium",
		"org_id":        "org-1",
		"authkey":       "hskey-x",
	}), &NoOpStreamWriter{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.Status != JobStatusSuccess {
		t.Fatalf("expected success, got %s: %v", res.Status, res.Error)
	}
	if res.Output["vmid"] != 105 || res.Output["pve_node"] != "pve1" {
		t.Errorf("unexpected output: %v", res.Output)
	}
	if len(fake.calls) != 1 || fake.calls[0] != "provision:i-1" {
		t.Errorf("unexpected calls: %v", fake.calls)
	}
}

func TestInstanceHandlerProvisionDedupesRedelivery(t *testing.T) {
	// The runner Nacks failed jobs, so a failed provision is redelivered on the
	// same per-node stream. A second attempt must be refused without touching
	// the provider (it could clone a second VM the platform never hears about).
	fake := &fakeInstanceProvider{failWith: errors.New("resize failed")}
	h := newTestInstanceHandler(fake, nil)
	payload := map[string]any{
		"instance_id": "i-dup", "instance_type": "small", "org_id": "o", "authkey": "k",
	}

	res, _ := h.Execute(context.Background(), instanceJob(JobTypeInstanceProvision, hypervisorQueue, payload), &NoOpStreamWriter{})
	if res.Status != JobStatusFailure {
		t.Fatalf("expected first attempt to fail, got %s", res.Status)
	}
	if len(fake.calls) != 1 {
		t.Fatalf("expected one provider call, got %v", fake.calls)
	}

	res, _ = h.Execute(context.Background(), instanceJob(JobTypeInstanceProvision, hypervisorQueue, payload), &NoOpStreamWriter{})
	if res.Status != JobStatusFailure {
		t.Fatalf("expected redelivery to fail terminally, got %s", res.Status)
	}
	if len(fake.calls) != 1 {
		t.Errorf("provider must not run again on redelivery: %v", fake.calls)
	}
	if !strings.Contains(res.Error.Error(), "already attempted") {
		t.Errorf("expected already-attempted error, got %v", res.Error)
	}
}

func TestInstanceHandlerProvisionFailureIsTerminal(t *testing.T) {
	fake := &fakeInstanceProvider{failWith: errors.New("org at cap")}
	h := newTestInstanceHandler(fake, nil)
	res, _ := h.Execute(context.Background(), instanceJob(JobTypeInstanceProvision, hypervisorQueue, map[string]any{
		"instance_id": "i-1", "instance_type": "small", "org_id": "o", "authkey": "k",
	}), &NoOpStreamWriter{})
	// Provisioning is not idempotent: never retry (a retry could double-clone).
	if res.Status != JobStatusFailure {
		t.Fatalf("expected terminal failure, got %s", res.Status)
	}
}

func TestInstanceHandlerLifecycleOps(t *testing.T) {
	cases := []struct {
		jobType string
		want    string
	}{
		{JobTypeInstanceStart, "start:105:i-1"},
		{JobTypeInstanceStop, "stop:105:i-1"},
		{JobTypeInstanceDestroy, "destroy:105:i-1"},
		{JobTypeInstanceStatus, "status:105"},
	}
	for _, tc := range cases {
		t.Run(tc.jobType, func(t *testing.T) {
			fake := &fakeInstanceProvider{}
			h := newTestInstanceHandler(fake, nil)
			res, err := h.Execute(context.Background(), instanceJob(tc.jobType, perNodeQueue, map[string]any{
				"instance_id": "i-1", "vmid": 105, "pve_node": "pve1", "node_id": "1008",
			}), &NoOpStreamWriter{})
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if res.Status != JobStatusSuccess {
				t.Fatalf("expected success, got %s: %v", res.Status, res.Error)
			}
			if len(fake.calls) != 1 || fake.calls[0] != tc.want {
				t.Errorf("unexpected calls: %v (want %s)", fake.calls, tc.want)
			}
		})
	}
}

func TestInstanceHandlerLifecycleRequiresVMID(t *testing.T) {
	h := newTestInstanceHandler(&fakeInstanceProvider{}, nil)
	res, _ := h.Execute(context.Background(), instanceJob(JobTypeInstanceStop, perNodeQueue, map[string]any{
		"instance_id": "i-1",
	}), &NoOpStreamWriter{})
	if res.Status != JobStatusFailure {
		t.Fatalf("expected failure without vmid, got %s", res.Status)
	}
}

func TestInstanceHandlerLifecycleFailureRetries(t *testing.T) {
	fake := &fakeInstanceProvider{failWith: errors.New("connection refused")}
	h := newTestInstanceHandler(fake, nil)
	res, _ := h.Execute(context.Background(), instanceJob(JobTypeInstanceStop, perNodeQueue, map[string]any{
		"instance_id": "i-1", "vmid": 105, "node_id": "1008",
	}), &NoOpStreamWriter{})
	if res.Status != JobStatusRetry {
		t.Fatalf("expected retry on transient lifecycle failure, got %s", res.Status)
	}
}

func TestInstanceHandlerUnconfiguredProviderFailsClearly(t *testing.T) {
	h := newTestInstanceHandler(nil, errors.New("proxmox is not configured on this node"))
	res, _ := h.Execute(context.Background(), instanceJob(JobTypeInstanceStatus, hypervisorQueue, map[string]any{
		"instance_id": "i-1", "vmid": 105,
	}), &NoOpStreamWriter{})
	if res.Status != JobStatusFailure {
		t.Fatalf("expected failure, got %s", res.Status)
	}
	if res.Error == nil || res.Output["error"] == "" {
		t.Error("expected a clear error message")
	}
}

func TestInstanceHandlerStatusPayloadUsesNumericVMID(t *testing.T) {
	// Redis payloads decode numbers as float64; ensure the typed decode copes.
	fake := &fakeInstanceProvider{}
	h := newTestInstanceHandler(fake, nil)
	res, _ := h.Execute(context.Background(), instanceJob(JobTypeInstanceStatus, hypervisorQueue, map[string]any{
		"instance_id": "i-1", "vmid": float64(105),
	}), &NoOpStreamWriter{})
	if res.Status != JobStatusSuccess {
		t.Fatalf("expected success, got %s: %v", res.Status, res.Error)
	}
	if fake.calls[0] != "status:105" {
		t.Errorf("vmid not decoded from float64: %v", fake.calls)
	}
}

func TestInstanceHandlerSuspendReportsActualState(t *testing.T) {
	for _, tc := range []struct {
		name       string
		payload    map[string]any
		statusRes  *proxmox.InstanceStatus
		wantCall   string
		wantStatus string
	}{
		{
			name:    "to RAM",
			payload: map[string]any{"instance_id": "i-1", "vmid": 105, "pve_node": "pve1", "node_id": "1008"},
			// PVE's real shape for a RAM-suspended guest: status stays
			// "running" while QEMU reports "paused".
			statusRes:  &proxmox.InstanceStatus{VMID: 105, Status: "running", QMPStatus: "paused"},
			wantCall:   "suspend:105:false",
			wantStatus: "paused",
		},
		{
			name:       "to disk",
			payload:    map[string]any{"instance_id": "i-1", "vmid": 105, "pve_node": "pve1", "to_disk": true, "node_id": "1008"},
			statusRes:  &proxmox.InstanceStatus{VMID: 105, Status: "stopped"},
			wantCall:   "suspend:105:true",
			wantStatus: "stopped",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeInstanceProvider{statusRes: tc.statusRes}
			h := newTestInstanceHandler(fake, nil)
			res, err := h.Execute(context.Background(), instanceJob(JobTypeInstanceSuspend, perNodeQueue, tc.payload), &NoOpStreamWriter{})
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if res.Status != JobStatusSuccess {
				t.Fatalf("expected success, got %s: %v", res.Status, res.Error)
			}
			if res.Output["state"] != tc.wantStatus {
				t.Errorf("state = %v, want actual hypervisor state %q", res.Output["state"], tc.wantStatus)
			}
			if len(fake.calls) != 2 || fake.calls[0] != tc.wantCall || fake.calls[1] != "status:105" {
				t.Errorf("unexpected calls: %v", fake.calls)
			}
		})
	}
}

func TestInstanceHandlerSuspendFailsClosedWhenStillRunning(t *testing.T) {
	// The provider accepts the suspend but the hypervisor still reports running:
	// the job must fail with the observed state, never report the requested one.
	fake := &fakeInstanceProvider{}
	h := newTestInstanceHandler(fake, nil)
	res, _ := h.Execute(context.Background(), instanceJob(JobTypeInstanceSuspend, perNodeQueue, map[string]any{
		"instance_id": "i-1", "vmid": 105, "node_id": "1008",
	}), &NoOpStreamWriter{})
	if res.Status != JobStatusFailure {
		t.Fatalf("expected failure, got %s", res.Status)
	}
	if res.Output["state"] != "running" {
		t.Errorf("state = %v, want the observed \"running\"", res.Output["state"])
	}
	if res.Error == nil || !strings.Contains(res.Error.Error(), "qmpstatus") {
		t.Errorf("expected a fail-closed suspend error, got %v", res.Error)
	}
}

func TestInstanceHandlerSuspendToRAMFailsClosedWhenStopped(t *testing.T) {
	// A suspend to RAM that reads back "stopped" did not keep the RAM image:
	// that is the to-disk outcome, so the to-RAM job must fail.
	fake := &fakeInstanceProvider{statusRes: &proxmox.InstanceStatus{VMID: 105, Status: "stopped"}}
	h := newTestInstanceHandler(fake, nil)
	res, _ := h.Execute(context.Background(), instanceJob(JobTypeInstanceSuspend, perNodeQueue, map[string]any{
		"instance_id": "i-1", "vmid": 105, "node_id": "1008",
	}), &NoOpStreamWriter{})
	if res.Status != JobStatusFailure {
		t.Fatalf("expected failure, got %s", res.Status)
	}
	if res.Output["state"] != "stopped" {
		t.Errorf("state = %v, want the observed \"stopped\"", res.Output["state"])
	}
}

func TestInstanceHandlerResumeReportsActualState(t *testing.T) {
	fake := &fakeInstanceProvider{statusRes: &proxmox.InstanceStatus{VMID: 105, Status: "running"}}
	h := newTestInstanceHandler(fake, nil)
	res, err := h.Execute(context.Background(), instanceJob(JobTypeInstanceResume, perNodeQueue, map[string]any{
		"instance_id": "i-1", "vmid": 105, "pve_node": "pve1",
	}), &NoOpStreamWriter{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.Status != JobStatusSuccess {
		t.Fatalf("expected success, got %s: %v", res.Status, res.Error)
	}
	if res.Output["state"] != "running" {
		t.Errorf("state = %v, want \"running\"", res.Output["state"])
	}
	if len(fake.calls) != 2 || fake.calls[0] != "resume:105" || fake.calls[1] != "status:105" {
		t.Errorf("unexpected calls: %v", fake.calls)
	}
}

func TestInstanceHandlerResumeFailsClosedWhenNotRunning(t *testing.T) {
	fake := &fakeInstanceProvider{statusRes: &proxmox.InstanceStatus{VMID: 105, Status: "paused"}}
	h := newTestInstanceHandler(fake, nil)
	res, _ := h.Execute(context.Background(), instanceJob(JobTypeInstanceResume, perNodeQueue, map[string]any{
		"instance_id": "i-1", "vmid": 105, "node_id": "1008",
	}), &NoOpStreamWriter{})
	if res.Status != JobStatusFailure {
		t.Fatalf("expected failure, got %s", res.Status)
	}
	if res.Output["state"] != "paused" {
		t.Errorf("state = %v, want the observed \"paused\"", res.Output["state"])
	}
}

func TestInstanceHandlerSnapshotReportsTemplate(t *testing.T) {
	fake := &fakeInstanceProvider{}
	h := newTestInstanceHandler(fake, nil)
	res, err := h.Execute(context.Background(), instanceJob(JobTypeInstanceSnapshot, perNodeQueue, map[string]any{
		"instance_id": "i-1", "vmid": 105, "node_id": "1008",
	}), &NoOpStreamWriter{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.Status != JobStatusSuccess {
		t.Fatalf("expected success, got %s: %v", res.Status, res.Error)
	}
	if res.Output["template"] != true || res.Output["state"] != "stopped" || res.Output["pve_node"] != "pve1" {
		t.Errorf("unexpected output: %v", res.Output)
	}
	// The fork source is the NEW template VMID, not the instance VMID.
	if res.Output["vmid"] != 106 || res.Output["template_vmid"] != 106 {
		t.Errorf("output must report the template VMID 106, got %v", res.Output)
	}
	if len(fake.calls) != 1 || fake.calls[0] != "snapshot:105" {
		t.Errorf("unexpected calls: %v", fake.calls)
	}
}

func TestInstanceHandlerSnapshotFailureRetries(t *testing.T) {
	// A plain API error is transient: the job is worth another attempt.
	fake := &fakeInstanceProvider{failWith: errors.New("connection reset")}
	h := newTestInstanceHandler(fake, nil)
	res, _ := h.Execute(context.Background(), instanceJob(JobTypeInstanceSnapshot, perNodeQueue, map[string]any{
		"instance_id": "i-1", "vmid": 105, "node_id": "1008",
	}), &NoOpStreamWriter{})
	if res.Status != JobStatusRetry {
		t.Fatalf("expected retry on transient snapshot failure, got %s", res.Status)
	}
}

func TestInstanceHandlerSnapshotVerificationFailureIsTerminal(t *testing.T) {
	// A post-mutation read-back that contradicts the job cannot be fixed by
	// retrying, so it fails the job instead of requeueing it.
	fake := &fakeInstanceProvider{failWith: fmt.Errorf(
		"clone VM 106 of VM 105 is not a template after snapshot: %w", proxmox.ErrVerification)}
	h := newTestInstanceHandler(fake, nil)
	res, _ := h.Execute(context.Background(), instanceJob(JobTypeInstanceSnapshot, perNodeQueue, map[string]any{
		"instance_id": "i-1", "vmid": 105, "node_id": "1008",
	}), &NoOpStreamWriter{})
	if res.Status != JobStatusFailure {
		t.Fatalf("expected failure on a verification error, got %s", res.Status)
	}
	if res.Error == nil || !strings.Contains(res.Error.Error(), "not a template") {
		t.Errorf("unexpected error: %v", res.Error)
	}
}

func TestInstanceHandlerLifecycleBindsInstanceIDToRef(t *testing.T) {
	// Suspend/resume/snapshot must carry the payload's instance_id into the
	// provider ref so the hypervisor-side guard can bind the guest's marker to
	// exactly this instance.
	cases := []struct {
		jobType   string
		statusRes *proxmox.InstanceStatus
	}{
		{JobTypeInstanceSuspend, &proxmox.InstanceStatus{VMID: 105, Status: "running", QMPStatus: "paused"}},
		{JobTypeInstanceResume, &proxmox.InstanceStatus{VMID: 105, Status: "running"}},
		{JobTypeInstanceSnapshot, nil},
	}
	for _, tc := range cases {
		t.Run(tc.jobType, func(t *testing.T) {
			fake := &fakeInstanceProvider{statusRes: tc.statusRes}
			h := newTestInstanceHandler(fake, nil)
			res, err := h.Execute(context.Background(), instanceJob(tc.jobType, perNodeQueue, map[string]any{
				"instance_id": "i-9", "vmid": 105, "pve_node": "pve1", "node_id": "1008",
			}), &NoOpStreamWriter{})
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if res.Status != JobStatusSuccess {
				t.Fatalf("expected success, got %s: %v", res.Status, res.Error)
			}
			if fake.lastRef.InstanceID != "i-9" {
				t.Errorf("provider ref must carry the payload instance_id, got %+v", fake.lastRef)
			}
		})
	}
}

func TestInstanceHandlerLifecycleOpsRequireInstanceID(t *testing.T) {
	// Without an instance id there is nothing to bind the guard to: fail closed
	// without ever calling the provider.
	for _, jt := range []string{JobTypeInstanceSuspend, JobTypeInstanceResume, JobTypeInstanceSnapshot} {
		t.Run(jt, func(t *testing.T) {
			fake := &fakeInstanceProvider{}
			h := newTestInstanceHandler(fake, nil)
			res, _ := h.Execute(context.Background(), instanceJob(jt, perNodeQueue, map[string]any{
				"vmid": 105, "node_id": "1008",
			}), &NoOpStreamWriter{})
			if res.Status != JobStatusFailure {
				t.Fatalf("expected failure without instance_id, got %s", res.Status)
			}
			if len(fake.calls) != 0 {
				t.Errorf("provider must not be invoked without an instance id: %v", fake.calls)
			}
		})
	}
}

func TestInstanceHandlerRefusedErrorsAreTerminal(t *testing.T) {
	// A guard refusal (wrong target guest) is deterministic: retrying the same
	// job would be refused the same way, so the handler fails instead of
	// requeueing.
	fake := &fakeInstanceProvider{failWith: fmt.Errorf(
		"VM 105 is not instance i-1 (description does not carry the marker for it): %w", proxmox.ErrRefused)}
	h := newTestInstanceHandler(fake, nil)
	res, _ := h.Execute(context.Background(), instanceJob(JobTypeInstanceSuspend, perNodeQueue, map[string]any{
		"instance_id": "i-1", "vmid": 105, "node_id": "1008",
	}), &NoOpStreamWriter{})
	if res.Status != JobStatusFailure {
		t.Fatalf("expected terminal failure on a refusal, got %s", res.Status)
	}
	if res.Error == nil || !strings.Contains(res.Error.Error(), "not instance") {
		t.Errorf("unexpected error: %v", res.Error)
	}
}

func TestInstanceHandlerNewLifecycleOpsRequireVMID(t *testing.T) {
	for _, jt := range []string{JobTypeInstanceSuspend, JobTypeInstanceResume, JobTypeInstanceSnapshot} {
		h := newTestInstanceHandler(&fakeInstanceProvider{}, nil)
		res, _ := h.Execute(context.Background(), instanceJob(jt, perNodeQueue, map[string]any{
			"instance_id": "i-1", "node_id": "1008",
		}), &NoOpStreamWriter{})
		if res.Status != JobStatusFailure {
			t.Errorf("%s: expected failure without vmid, got %s", jt, res.Status)
		}
	}
}

func TestInstanceHandlerQueuePolicyPerJobType(t *testing.T) {
	// Jobs that interrupt a guest or copy its disk are node-targeted only.
	// Pin every INSTANCE_* job type's accepted queues.
	type want struct {
		hypervisor bool
		perNode    bool
	}
	policy := map[string]want{
		JobTypeInstanceProvision: {hypervisor: true, perNode: true},
		JobTypeInstanceStart:     {hypervisor: true, perNode: true},
		JobTypeInstanceStatus:    {hypervisor: true, perNode: true},
		JobTypeInstanceSuspend:   {hypervisor: false, perNode: true},
		JobTypeInstanceResume:    {hypervisor: true, perNode: true},
		JobTypeInstanceSnapshot:  {hypervisor: false, perNode: true},
		// Guest interruption: per-node stream only.
		JobTypeInstanceStop:    {hypervisor: false, perNode: true},
		JobTypeInstanceDestroy: {hypervisor: false, perNode: true},
	}
	base := func(jobType string) map[string]any {
		p := map[string]any{"instance_id": "i-1", "vmid": 105, "node_id": "1008"}
		if jobType == JobTypeInstanceProvision {
			p["instance_type"] = "small"
			p["org_id"] = "o"
			p["authkey"] = "k"
		}
		return p
	}
	for jobType, want := range policy {
		for _, q := range []struct {
			name     string
			queue    string
			accepted bool
		}{
			{"hypervisor", hypervisorQueue, want.hypervisor},
			{"per-node", perNodeQueue, want.perNode},
			{"org-pool", orgPoolQueue, false},
		} {
			t.Run(jobType+"/"+q.name, func(t *testing.T) {
				fake := &fakeInstanceProvider{}
				if jobType == JobTypeInstanceSuspend {
					fake.statusRes = &proxmox.InstanceStatus{VMID: 105, Status: "running", QMPStatus: "paused"}
				}
				h := newTestInstanceHandler(fake, nil)
				res, err := h.Execute(context.Background(), instanceJob(jobType, q.queue, base(jobType)), &NoOpStreamWriter{})
				if err != nil {
					t.Fatalf("Execute: %v", err)
				}
				if q.accepted {
					if res.Status != JobStatusSuccess {
						t.Fatalf("queue %s should be accepted, got %s: %v", q.name, res.Status, res.Error)
					}
					return
				}
				if res.Status != JobStatusFailure {
					t.Fatalf("queue %s should be refused, got %s", q.name, res.Status)
				}
				if len(fake.calls) != 0 {
					t.Errorf("provider must not be invoked for refused queue: %v", fake.calls)
				}
			})
		}
	}
}

func TestInstanceHandlerDestructiveJobsRequireMatchingPayloadNodeID(t *testing.T) {
	cases := []struct {
		name    string
		queue   string
		nodeID  string
		handler string
	}{
		{"wrong node", perNodeQueue, "1009", "1008"},
		{"missing payload node", perNodeQueue, "", "1008"},
		{"hypervisor queue", hypervisorQueue, "1008", "1008"},
		{"peer node stream", "jobs:v1:shell:org_test:node:2002", "1008", "1008"},
		{"handler without node id", perNodeQueue, "1008", ""},
	}
	for _, tc := range cases {
		for _, jobType := range []string{JobTypeInstanceStop, JobTypeInstanceSuspend, JobTypeInstanceSnapshot, JobTypeInstanceDestroy} {
			t.Run(jobType+"/"+tc.name, func(t *testing.T) {
				fake := &fakeInstanceProvider{}
				h := NewInstanceHandler(InstanceHandlerConfig{
					Provider: func() (InstanceProvider, error) { return fake, nil },
					NodeID:   tc.handler,
				})
				payload := map[string]any{"instance_id": "i-1", "vmid": 105}
				if tc.nodeID != "" {
					payload["node_id"] = tc.nodeID
				}
				res, err := h.Execute(context.Background(), instanceJob(jobType, tc.queue, payload), &NoOpStreamWriter{})
				if err != nil {
					t.Fatalf("Execute: %v", err)
				}
				if res.Status != JobStatusFailure {
					t.Fatalf("expected refusal, got %s", res.Status)
				}
				if len(fake.calls) != 0 {
					t.Errorf("provider must not be invoked: %v", fake.calls)
				}
			})
		}
	}
}
