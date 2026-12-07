package worker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/jobprivacy"
)

// A DOCUMENT_PARSE page rides the Redis stream entry as base64. Once the job is
// terminal (acknowledged or failed) the entry must be gone, not left in the
// stream with the page in it; any other job type keeps its entry.
func TestDocumentParseAckRemovesThePageFromTheStream(t *testing.T) {
	page := base64.StdEncoding.EncodeToString(dpPNG(t))
	for _, terminal := range []string{"ack", "fail"} {
		t.Run(terminal, func(t *testing.T) {
			raw, url := fileFetchDisposableRedis(t)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			queue := "jobs:v1:docparse:test"
			source := NewRedisSource(RedisSourceConfig{URL: url, QueueName: queue, ConsumerGroup: "workers", BlockMs: 1, LogFn: func(string, string) {}})
			if err := source.Connect(ctx); err != nil {
				t.Fatal(err)
			}
			defer source.Close()

			payload, _ := json.Marshal(map[string]any{jobprivacy.BytesKey: page, "content_type": "image/png"})
			id := enqueueTestJob(t, raw, queue, map[string]any{"jobId": "dp-job", "type": JobTypeDocumentParse, "payload": string(payload)})
			job, err := source.Next(ctx)
			if err != nil || job == nil {
				t.Fatalf("read job: %v", err)
			}
			// The decoded job renders without the page.
			rendered, _ := json.Marshal(job)
			if strings.Contains(string(rendered), page[:32]) || strings.Contains(fmt.Sprintf("%v", job), page[:32]) {
				t.Fatal("a rendering of the job carries the page")
			}
			if terminal == "ack" {
				err = source.Ack(ctx, job)
			} else {
				err = source.Fail(ctx, job, errors.New("synthetic failure"), nil)
			}
			if err != nil {
				t.Fatal(err)
			}
			if rows, err := raw.XRange(ctx, queue, id, id).Result(); err != nil || len(rows) != 0 {
				t.Fatalf("terminal DOCUMENT_PARSE delivery left the page in the stream: %v %v", err, rows)
			}
		})
	}
}

// The removal is scoped to the job type: an ordinary job keeps its entry.
func TestDocumentParseAckScopeDoesNotReachOtherJobTypes(t *testing.T) {
	raw, url := fileFetchDisposableRedis(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	queue := "jobs:v1:docparse:scope"
	source := NewRedisSource(RedisSourceConfig{URL: url, QueueName: queue, ConsumerGroup: "workers", BlockMs: 1, LogFn: func(string, string) {}})
	if err := source.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	id := enqueueTestJob(t, raw, queue, map[string]any{"jobId": "other", "type": JobTypeLLMInference, "payload": `{}`})
	job, err := source.Next(ctx)
	if err != nil || job == nil {
		t.Fatal("fixture job not read")
	}
	if err := source.Ack(ctx, job); err != nil {
		t.Fatal(err)
	}
	if rows, err := raw.XRange(ctx, queue, id, id).Result(); err != nil || len(rows) != 1 {
		t.Fatal("another job type's entry was removed")
	}
}
