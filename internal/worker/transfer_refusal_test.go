package worker

import (
	"context"
	"testing"
	"time"
)

func TestRunnerTerminalTransferRefusalDoesNotRetry(t *testing.T) {
	for _, tc := range []struct {
		kind    string
		payload map[string]any
		reason  string
	}{
		{JobTypeObjectPull, map[string]any{"url": "http://example.invalid/object", "dest_path": "file.bin", "max_bytes": "1"}, "invalid_url"},
		{JobTypeFileFetch, map[string]any{"url": "http://example.invalid/object"}, "invalid_capability_url"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			source := NewMockJobSource("test", nil)
			handlers := CreateLegacyHandlersWithOpts(LegacyHandlerOpts{WorkspaceDir: t.TempDir(), FileFetchOrigin: func() string { return "https://example.invalid" }, ServiceOrgID: "synthetic", ServiceNodeID: "synthetic"})
			runner := NewRunner(source, handlers, RunnerConfig{WorkerID: "synthetic-worker"})
			stream := &MockStreamWriter{}
			job := &Job{ID: "synthetic-transfer", Type: tc.kind, SourceQueue: "jobs:v1:shell:org_synthetic:node:synthetic", Payload: tc.payload, Metadata: JobMetadata{Attempts: 1, MaxAttempts: 3}}
			if runner.executeJob(context.Background(), job, stream, time.Now(), false, 0) {
				t.Fatal("refusal reported success")
			}
			if stream.errorCount != 1 || stream.endCount != 0 || len(source.FailedJobs()) != 1 || len(source.NackedJobs()) != 0 {
				t.Fatalf("refusal not terminal: errors=%d ends=%d failed=%d nacked=%d", stream.errorCount, stream.endCount, len(source.FailedJobs()), len(source.NackedJobs()))
			}
			if source.FailedData()[0]["reason"] != tc.reason {
				t.Fatalf("failure reason = %v", source.FailedData()[0]["reason"])
			}
		})
	}
}

func TestObjectPullSharedPoolIsTerminallyRefused(t *testing.T) {
	source := NewMockJobSource("test", nil)
	handlers := CreateLegacyHandlersWithOpts(LegacyHandlerOpts{
		WorkspaceDir: t.TempDir(), ServiceOrgID: "synthetic", ServiceNodeID: "synthetic",
	})
	runner := NewRunner(source, handlers, RunnerConfig{WorkerID: "synthetic-worker"})
	job := &Job{ID: "synthetic-transfer", Type: JobTypeObjectPull,
		SourceQueue: "jobs:v1:shell:org_synthetic", Payload: map[string]any{
			"url": "https://example.invalid/object", "dest_path": "file.bin", "max_bytes": "1",
		}, Metadata: JobMetadata{Attempts: 1, MaxAttempts: 3}}
	if runner.executeJob(context.Background(), job, &MockStreamWriter{}, time.Now(), false, 0) {
		t.Fatal("shared-pool delivery reported success")
	}
	if len(source.FailedJobs()) != 1 || len(source.NackedJobs()) != 0 || source.FailedData()[0]["reason"] != "invalid_source_queue" {
		t.Fatalf("shared-pool refusal: failed=%d nacked=%d metadata=%v", len(source.FailedJobs()), len(source.NackedJobs()), source.FailedData())
	}
}
