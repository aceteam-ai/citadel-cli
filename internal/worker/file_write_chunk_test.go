package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/jobprivacy"
	redisclient "github.com/aceteam-ai/citadel-cli/internal/redis"
	"github.com/aceteam-ai/citadel-cli/internal/redisapi"
)

const syntheticChunk = "c3ludGhldGljLXByaXZhdGUtYnl0ZXM="

func TestFileWriteChunkAdvertisementFollowsFilesPermission(t *testing.T) {
	files := true
	handlers := CreateLegacyHandlersWithOpts(LegacyHandlerOpts{
		WorkspaceDir: t.TempDir(), FilesEnabled: func() bool { return files },
		ServiceOrgID: "synthetic", ServiceNodeID: "synthetic",
	})
	runner := NewRunner(nil, handlers, RunnerConfig{})
	if !slices.Contains(runner.SupportedJobTypes(), JobTypeFileWriteChunk) {
		t.Skip("create-only staging unavailable")
	}
	// JSON numbers must reach the handler in decimal form, not in the
	// scientific notation fmt.Sprint gives a large float64.
	job := &Job{ID: "synthetic", Type: JobTypeFileWriteChunk, SourceQueue: "jobs:v1:shell:org_synthetic:node:synthetic",
		Payload:  map[string]any{"upload_id": "up", "dest_path": "f.bin", "total_size": float64(50000000), "offset": float64(30000000), "content": syntheticChunk},
		Metadata: JobMetadata{Attempts: 1, MaxAttempts: 3}}
	source := NewMockJobSource("test", nil)
	runner = NewRunner(source, handlers, RunnerConfig{WorkerID: "synthetic-worker"})
	stream := &MockStreamWriter{}
	if runner.executeJob(context.Background(), job, stream, time.Now(), false, 0) {
		t.Fatal("out-of-order chunk reported success")
	}
	if stream.errorCount != 1 || len(source.FailedJobs()) != 1 || len(source.NackedJobs()) != 0 || source.FailedData()[0]["reason"] != "out_of_order" {
		t.Fatalf("refusal not terminal: errors=%d nacked=%d data=%v", stream.errorCount, len(source.NackedJobs()), source.FailedData())
	}
	files = false
	if slices.Contains(runner.SupportedJobTypes(), JobTypeFileWriteChunk) {
		t.Fatal("advertised after Files was revoked")
	}
}

func TestFileWriteChunkContentNeverRetained(t *testing.T) {
	payload := map[string]any{"upload_id": "up", "content": syntheticChunk}
	raw, _ := json.Marshal(payload)
	for _, job := range []any{
		&Job{Type: JobTypeFileWriteChunk, Payload: payload, RawPayload: raw},
		&redisclient.Job{Type: JobTypeFileWriteChunk, Payload: payload, RawPayload: raw, RawData: map[string]any{"payload": string(raw)}},
		&redisapi.Job{Type: JobTypeFileWriteChunk, Payload: payload, RawPayload: raw, RawData: map[string]any{"payload": string(raw)}},
	} {
		encoded, err := json.Marshal(job)
		if err != nil || strings.Contains(string(encoded)+fmt.Sprintf("%v %+v %#v %s", job, job, job, job), syntheticChunk) {
			t.Fatalf("%T diagnostic contains file bytes (%v)", job, err)
		}
	}
	if jobprivacy.Payload(JobTypeFileWriteChunk, payload) != nil ||
		strings.Contains(jobprivacy.Error(JobTypeFileWriteChunk, payload, fmt.Errorf("bad %s", syntheticChunk)).Error(), syntheticChunk) {
		t.Fatal("retained copy contains file bytes")
	}
}

func TestFileWriteChunkAckRemovesStreamEntry(t *testing.T) {
	raw, url := fileFetchDisposableRedis(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	queue := "jobs:v1:privacy:node:fixture"
	source := NewRedisSource(RedisSourceConfig{URL: url, QueueName: queue, ConsumerGroup: "workers", BlockMs: 1, LogFn: func(string, string) {}})
	if err := source.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	id := enqueueTestJob(t, raw, queue, map[string]any{"jobId": "synthetic", "type": JobTypeFileWriteChunk, "payload": `{"content":"` + syntheticChunk + `"}`})
	job, err := source.Next(ctx)
	if err != nil || job == nil {
		t.Fatal("delivery failed")
	}
	if err := source.Ack(ctx, job); err != nil {
		t.Fatal(err)
	}
	if rows, err := raw.XRange(ctx, queue, id, id).Result(); err != nil || len(rows) != 0 {
		t.Fatal("file bytes retained after ACK")
	}
}
