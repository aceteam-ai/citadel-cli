package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
)

// TestToolchainJobsAreRegistered pins that both declared-session toolchain jobs
// reach a handler on a node with no optional directories configured and Shell
// not disabled: they read the declaration from the node's own store and need
// no workspace or manifest.
func TestToolchainJobsAreRegistered(t *testing.T) {
	runner := NewRunner(NewMockJobSource("fake", nil), CreateLegacyHandlersWithOpts(LegacyHandlerOpts{}), RunnerConfig{})
	for _, jobType := range []string{JobTypeToolchainCheck, JobTypeToolchainEnsure} {
		if !runner.CanHandle(jobType) {
			t.Fatalf("%s is not registered with default options", jobType)
		}
	}
}

// TestToolchainEnsureFollowsShellPermission: TOOLCHAIN_ENSURE runs build code,
// so it is neither registered nor advertised while Shell is off, and a live
// revocation closes it. The read-only TOOLCHAIN_CHECK stays available.
func TestToolchainEnsureFollowsShellPermission(t *testing.T) {
	disabled := NewRunner(NewMockJobSource("fake", nil), CreateLegacyHandlersWithOpts(LegacyHandlerOpts{ShellDisabled: true}), RunnerConfig{})
	if disabled.CanHandle(JobTypeToolchainEnsure) {
		t.Fatal("TOOLCHAIN_ENSURE handled with Shell disabled")
	}
	if !disabled.CanHandle(JobTypeToolchainCheck) {
		t.Fatal("TOOLCHAIN_CHECK must stay available with Shell disabled")
	}
	live := true
	runner := NewRunner(NewMockJobSource("fake", nil), CreateLegacyHandlersWithOpts(LegacyHandlerOpts{ShellEnabled: func() bool { return live }}), RunnerConfig{})
	if !runner.CanHandle(JobTypeToolchainEnsure) {
		t.Fatal("TOOLCHAIN_ENSURE not handled with live Shell on")
	}
	live = false
	if runner.CanHandle(JobTypeToolchainEnsure) {
		t.Fatal("TOOLCHAIN_ENSURE still handled after live Shell revocation")
	}
}

type countingToolchainHandler struct{ runs int }

func (h *countingToolchainHandler) Execute(jobs.JobContext, *nexus.Job) ([]byte, error) {
	h.runs++
	return []byte("{}"), nil
}

// TestToolchainEnsureNeedsPerNodeStream: a TOOLCHAIN_ENSURE from a shared org
// pool, or with no queue, never reaches the handler.
func TestToolchainEnsureNeedsPerNodeStream(t *testing.T) {
	h := &countingToolchainHandler{}
	adapter := newToolchainAdapter(JobTypeToolchainEnsure, h, func() bool { return true })
	for _, queue := range []string{"", "jobs:v1:shell:org_o", "jobs:v1:gpu-general"} {
		job := &Job{ID: "j", Type: JobTypeToolchainEnsure, SourceQueue: queue, Payload: map[string]any{"session": "s"}}
		result, err := adapter.Execute(context.Background(), job, &MockStreamWriter{})
		var refusal *jobs.ShellRefusal
		if !errors.As(err, &refusal) || refusal.Reason != "per_node_stream_required" || result.Status != JobStatusFailure {
			t.Fatalf("queue %q: want per_node_stream_required refusal, got %v (%+v)", queue, err, result)
		}
	}
	if h.runs != 0 {
		t.Fatalf("handler ran %d times for refused queues", h.runs)
	}
	job := &Job{ID: "j", Type: JobTypeToolchainEnsure, SourceQueue: "jobs:v1:shell:org_o:node:42", Payload: map[string]any{"session": "s"}}
	if _, err := adapter.Execute(context.Background(), job, &MockStreamWriter{}); err != nil {
		t.Fatalf("per-node TOOLCHAIN_ENSURE refused: %v", err)
	}
	if h.runs != 1 {
		t.Fatalf("handler runs = %d, want 1", h.runs)
	}
}

func TestToolchainCheckNeedsPerNodeStream(t *testing.T) {
	h := &countingToolchainHandler{}
	adapter := newToolchainAdapter(JobTypeToolchainCheck, h, nil)
	for _, queue := range []string{"", "jobs:v1:shell:org_o", "jobs:v1:gpu-general"} {
		job := &Job{ID: "j", Type: JobTypeToolchainCheck, SourceQueue: queue, Payload: map[string]any{"session": "s"}}
		result, err := adapter.Execute(context.Background(), job, &MockStreamWriter{})
		var refusal *jobs.ShellRefusal
		if !errors.As(err, &refusal) || refusal.Reason != "per_node_stream_required" || result.Status != JobStatusFailure {
			t.Fatalf("queue %q: want per_node_stream_required refusal, got %v (%+v)", queue, err, result)
		}
	}
	if h.runs != 0 {
		t.Fatalf("handler ran %d times for refused queues", h.runs)
	}
}

// Keep the queue gate pinned at the actual registration site. A plain legacy
// adapter substituted there must fail this test even if newToolchainAdapter
// itself still passes its direct tests above.
func TestRegisteredToolchainJobsRejectSharedStreams(t *testing.T) {
	handlers := CreateLegacyHandlersWithOpts(LegacyHandlerOpts{})
	for _, jobType := range []string{JobTypeToolchainCheck, JobTypeToolchainEnsure} {
		var registered JobHandler
		for _, handler := range handlers {
			if handler.CanHandle(jobType) {
				registered = handler
				break
			}
		}
		if registered == nil {
			t.Fatalf("%s not registered", jobType)
		}
		for _, queue := range []string{"", "jobs:v1:shell:org_o", "jobs:v1:gpu-general"} {
			job := &Job{ID: "j", Type: jobType, SourceQueue: queue, Payload: map[string]any{"session": "fixture"}}
			result, err := registered.Execute(context.Background(), job, &MockStreamWriter{})
			var refusal *jobs.ShellRefusal
			if !errors.As(err, &refusal) || refusal.Reason != "per_node_stream_required" || result.Status != JobStatusFailure {
				t.Fatalf("%s queue %q: want stream refusal, got %v (%+v)", jobType, queue, err, result)
			}
		}
	}
}
