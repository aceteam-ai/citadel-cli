package worker

import (
	"context"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/reconcile"
)

func TestReconcileNudgeExactOwnStream(t *testing.T) {
	for _, tc := range []struct {
		name, source, queue string
		allowed             bool
	}{
		{"own API stream", "redis-api", "jobs:v1:shell:org_example:node:42", true},
		{"own Redis stream", "redis", "jobs:v1:shell:org_example:node:42", true},
		{"shared pool", "redis-api", "jobs:v1:shell:org_example", false},
		{"other node", "redis-api", "jobs:v1:shell:org_example:node:43", false},
		{"other org", "redis-api", "jobs:v1:shell:org_other:node:42", false},
		{"forged websocket label", "websocket", "jobs:v1:shell:org_example:node:42", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			h := NewReconcileNudgeHandler(ReconcileNudgeConfig{
				OrgID: "example", NodeID: "42", Nudge: func() bool { calls++; return true },
			})
			job := &Job{Type: JobTypeReconcile, Source: tc.source, SourceQueue: tc.queue,
				Payload: map[string]any{"source_queue": "jobs:v1:shell:org_example:node:42"}}
			res, err := h.Execute(context.Background(), job, nil)
			if err != nil || (res.Status == JobStatusSuccess) != tc.allowed || (calls == 1) != tc.allowed {
				t.Fatalf("status=%s calls=%d err=%v", res.Status, calls, err)
			}
			if !h.CanHandle(JobTypeReconcile) || h.CanHandle(JobTypeModuleSet) {
				t.Fatal("incorrect job routing")
			}
		})
	}
}

func TestReconcileNudgeKillSwitchAndUnavailableLoop(t *testing.T) {
	job := &Job{Type: JobTypeReconcile, Source: "redis-api", SourceQueue: "jobs:v1:shell:org_example:node:42"}
	calls := 0
	h := NewReconcileNudgeHandler(ReconcileNudgeConfig{
		OrgID: "example", NodeID: "42", Disabled: reconcile.PullDisabled,
		Nudge: func() bool { calls++; return true },
	})
	t.Setenv(reconcile.PullEnvVar, "false")
	res, err := h.Execute(context.Background(), job, nil)
	if err != nil || res.Status != JobStatusSuccess || res.Output["nudged"] != false || calls != 0 {
		t.Fatalf("disabled result=%+v calls=%d err=%v", res, calls, err)
	}
	t.Setenv(reconcile.PullEnvVar, "true")
	res, err = h.Execute(context.Background(), job, nil)
	if err != nil || res.Status != JobStatusSuccess || res.Output["nudged"] != true || calls != 1 {
		t.Fatalf("enabled result=%+v calls=%d err=%v", res, calls, err)
	}
	missing := NewReconcileNudgeHandler(ReconcileNudgeConfig{OrgID: "example", NodeID: "42"})
	res, err = missing.Execute(context.Background(), job, nil)
	if err != nil || res.Status != JobStatusFailure {
		t.Fatalf("missing loop result=%+v err=%v", res, err)
	}
}
