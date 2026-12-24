package worker

import (
	"errors"
	"fmt"
	"testing"
)

// A failed run's step log and stderr tail reach the job output, and the
// wrapped error still decides failure versus retry.
func TestRunJobTemplate_FailureCarriesStepTelemetry(t *testing.T) {
	steps := []TemplateStep{
		{Name: "validate", StartedAt: "2026-01-01T00:00:00.001Z", EndedAt: "2026-01-01T00:00:00.002Z", Status: "ok", Params: map[string]any{}},
		{Name: "runner_launch", StartedAt: "2026-01-01T00:00:00.003Z", EndedAt: "2026-01-01T00:00:00.004Z", Status: "failed", Params: map[string]any{"handler": "audio-mix"}},
	}
	for _, tc := range []struct {
		name       string
		inner      error
		wantStatus JobStatus
	}{
		{name: "terminal", inner: errors.New("builtin \"audio-mix\": ffmpeg exited 1"), wantStatus: JobStatusFailure},
		{name: "transient", inner: fmt.Errorf("%w: engine busy", ErrTemplateTransient), wantStatus: JobStatusRetry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ops := &fakeTemplateOps{err: &TemplateRunError{
				Err: tc.inner, Steps: steps, StepsSHA256: "sha256:abc", DurationMs: 4,
				NodeVersion: "v1.2.3", NodeCommit: "deadbeef", StderrTail: "ffmpeg exited 1",
			}}
			res, err := tmplRunJob(ops, tmplPerNodeQueue, tmplPayload(t, tmplBuiltinRunner, tmplInSchema, tmplOutSchema))
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != tc.wantStatus {
				t.Fatalf("status = %q, want %q", res.Status, tc.wantStatus)
			}
			out := res.Output
			if msg, _ := out["error"].(string); msg == "" {
				t.Fatalf("error key lost: %v", out)
			}
			got, ok := out["steps"].([]any)
			if !ok || len(got) != 2 {
				t.Fatalf("steps = %#v", out["steps"])
			}
			if last := got[1].(map[string]any); last["status"] != "failed" || last["name"] != "runner_launch" {
				t.Fatalf("last step = %v", last)
			}
			for k, want := range map[string]any{"stderr_tail": "ffmpeg exited 1", "steps_sha256": "sha256:abc", "node_version": "v1.2.3", "node_commit": "deadbeef", "duration_ms": float64(4)} {
				if out[k] != want {
					t.Fatalf("%s = %v, want %v", k, out[k], want)
				}
			}
		})
	}
}

// An ordinary error (no telemetry) leaves the failure output unchanged.
func TestRunJobTemplate_PlainErrorHasNoTelemetry(t *testing.T) {
	ops := &fakeTemplateOps{err: errors.New("boom")}
	res, err := tmplRunJob(ops, tmplPerNodeQueue, tmplPayload(t, tmplBuiltinRunner, tmplInSchema, tmplOutSchema))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Output) != 1 {
		t.Fatalf("output = %v, want only error", res.Output)
	}
}
