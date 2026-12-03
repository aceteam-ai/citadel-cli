package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/aceteam-ai/citadel-cli/internal/redisapi"
)

func TestAPISourceUnservedNackRetainsRetryStatus(t *testing.T) {
	var stored map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/fabric/redis/kv" || r.Method != http.MethodPost {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		var req struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if req.Key != "job:synthetic:status" {
			t.Errorf("status key = %q", req.Key)
		}
		if err := json.Unmarshal([]byte(req.Value), &stored); err != nil {
			t.Error(err)
		}
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer server.Close()
	source := &APISource{client: redisapi.NewClient(redisapi.ClientConfig{BaseURL: server.URL})}
	job := &Job{ID: "synthetic", Type: JobTypeLLMInference, Payload: map[string]any{"model": "synthetic-model"}}
	if err := source.Nack(context.Background(), job, &InferenceUnservedError{Cause: errors.New("synthetic refusal")}); err != nil {
		t.Fatal(err)
	}
	if stored["status"] != "retry" || stored["reason"] != "engine_not_serving" {
		t.Fatalf("retained status = %v", stored)
	}
	if _, leaked := stored["error"]; leaked {
		t.Fatalf("retry retained an error: %v", stored)
	}
}

func TestRedisUnservedInferenceRedeliversToPeer(t *testing.T) {
	const queue = "jobs:v1:gpu-general"
	mr, source, raw := setupWorkerIntegration(t, queue, 3)
	peer := NewRedisSource(RedisSourceConfig{
		URL: "redis://" + mr.Addr(), QueueName: queue,
		ConsumerGroup: "test-workers", BlockMs: 50, MaxAttempts: 3,
		LogFn: func(string, string) {},
	})
	if err := peer.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	originalID := enqueueTestJob(t, raw, queue, map[string]any{
		"jobId": "synthetic-inference", "type": JobTypeLLMInference,
		"payload": `{"model":"synthetic-model"}`, "enqueuedAt": "2026-01-01T00:00:00Z",
	})
	job, err := source.Next(context.Background())
	if err != nil || job == nil {
		t.Fatalf("first claim = %v, %v", job, err)
	}
	// Model a poll that started before the handler refused this job. The
	// replacement must not be published until that read has finished.
	inFlight := source.beginPoll(time.Now())
	nackDone := make(chan error, 1)
	go func() {
		nackDone <- source.Nack(context.Background(), job, &InferenceUnservedError{Cause: errors.New("synthetic engine unavailable")})
	}()
	deadline := time.Now().Add(time.Second)
	for {
		source.mu.RLock()
		yielding := source.yielding[queue]
		source.mu.RUnlock()
		if yielding {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("unserved queue was not yielded")
		}
		time.Sleep(time.Millisecond)
	}
	if entries, err := raw.XRange(context.Background(), queue, "-", "+").Result(); err != nil || len(entries) != 1 {
		t.Fatalf("replacement published before prior read drained: %d, %v", len(entries), err)
	}
	source.endPoll(inFlight)
	select {
	case err := <-nackDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("unserved Nack did not finish after poll drained")
	}
	if queues := source.pollQueues(time.Now()); len(queues) != 0 {
		t.Fatalf("refusing worker can immediately reclaim its own job: %v", queues)
	}
	if queues := source.pollQueues(time.Now().Add(unservedQueueYield + time.Second)); len(queues) != 1 || queues[0] != queue {
		t.Fatalf("queue did not resume after yield: %v", queues)
	}
	// The original delivery is ACKed and a new stream entry is available
	// immediately, even though the normal reclaim floor is hours long.
	pending, err := raw.XPendingExt(context.Background(), &goredis.XPendingExtArgs{
		Stream: queue, Group: "test-workers", Start: originalID, End: originalID, Count: 1,
	}).Result()
	if err != nil || len(pending) != 0 {
		t.Fatalf("original delivery still pending: %v, %v", pending, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	claimed, err := peer.Next(ctx)
	if err != nil || claimed == nil || claimed.ID != job.ID {
		t.Fatalf("peer redelivery = %v, %v", claimed, err)
	}
	if claimed.MessageID == originalID || claimed.Payload["model"] != "synthetic-model" {
		t.Fatalf("peer received wrong delivery: %v", claimed)
	}
	if err := peer.Ack(ctx, claimed); err != nil {
		t.Fatal(err)
	}
	const cpuQueue = "jobs:v1:cpu-general"
	if err := source.AddQueue(ctx, cpuQueue); err != nil {
		t.Fatal(err)
	}
	enqueueTestJob(t, raw, cpuQueue, map[string]any{
		"jobId": "synthetic-cpu", "type": JobTypeShellCommand, "payload": `{}`,
	})
	cpuJob, err := source.Next(ctx)
	if err != nil || cpuJob == nil || cpuJob.ID != "synthetic-cpu" {
		t.Fatalf("worker did not continue polling unpaused queue: %v, %v", cpuJob, err)
	}
	if err := source.Nack(ctx, job, &InferenceUnservedError{}); err == nil {
		t.Fatal("duplicate nack recreated a delivery")
	}
}
