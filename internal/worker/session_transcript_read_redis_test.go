package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/redisapi"
)

// The request entry (cursor, binding, passcode) is deleted when the job is
// acknowledged, and the answer is never stored in Redis by the node.
func TestSessionTranscriptReadDirectRedisAckDeletesEntryAndStoresNoResult(t *testing.T) {
	for _, outcome := range []string{"success", "refusal"} {
		t.Run(outcome, func(t *testing.T) {
			queue := "jobs:v1:shell:org_org:node:42"
			_, source, raw := setupWorkerIntegration(t, queue, 3)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			env := newTranscriptEnv(transcriptBody(4, func(i int) string { return fmt.Sprintf("turn %d %s", i, transcriptCanary) }))
			if outcome == "refusal" {
				env.resolveE = ErrSessionUnbound
			}
			payload, _ := json.Marshal(transcriptJob(map[string]any{"direction": "older", "max_turns": "10"}).Payload)
			id := enqueueTestJob(t, raw, queue, map[string]any{"jobId": "transcript-1", "type": JobTypeSessionTranscriptRead, "payload": string(payload)})

			sub := raw.Subscribe(ctx, "stream:v1:transcript-1")
			defer sub.Close()
			if _, err := sub.Receive(ctx); err != nil {
				t.Fatal(err)
			}
			events := sub.Channel()

			job, err := source.Next(ctx)
			if err != nil || job == nil {
				t.Fatalf("delivery failed: %v", err)
			}
			if job.Type != JobTypeSessionTranscriptRead || job.Source != "redis" || job.SourceQueue != queue {
				t.Fatalf("job %s from %s on %s", job.Type, job.Source, job.SourceQueue)
			}
			if rows, err := raw.XRange(ctx, queue, id, id).Result(); err != nil || len(rows) != 1 {
				t.Fatal("request entry missing while the job is in flight")
			}
			runner := NewRunner(source, []JobHandler{env.handler()}, RunnerConfig{NodeID: "42", ActivityFn: func(string, string) {}})
			runner.WithStreamWriterFactory(CreateRedisStreamWriterFactory(ctx, source))
			proceed, stream, start := runner.claimJob(ctx, job)
			if !proceed {
				t.Fatal("claim refused")
			}
			runner.executeJob(ctx, job, stream, start, false, 0)

			var terminal string
			deadline := time.After(3 * time.Second)
			for terminal == "" {
				select {
				case message := <-events:
					if strings.Contains(message.Payload, `"type":"end"`) || strings.Contains(message.Payload, `"type":"error"`) {
						terminal = message.Payload
					}
				case <-deadline:
					t.Fatal("no terminal event published")
				}
			}
			if got := strings.Contains(terminal, transcriptCanary); got != (outcome == "success") {
				t.Fatalf("terminal event carries the conversation = %v on %s", got, outcome)
			}

			if rows, err := raw.XRange(ctx, queue, id, id).Result(); err != nil || len(rows) != 0 {
				t.Fatalf("the request entry survived acknowledgment: %v %v", err, rows)
			}
			if pending, err := raw.XPending(ctx, queue, "test-workers").Result(); err != nil || pending.Count != 0 {
				t.Fatal("job remained pending")
			}
			keys, err := raw.Keys(ctx, "*").Result()
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range keys {
				var stored any
				switch raw.Type(ctx, key).Val() {
				case "stream":
					stored, err = raw.XRange(ctx, key, "-", "+").Result()
				case "hash":
					stored, err = raw.HGetAll(ctx, key).Result()
				case "string":
					stored, err = raw.Get(ctx, key).Result()
				case "list":
					stored, err = raw.LRange(ctx, key, 0, -1).Result()
				case "set":
					stored, err = raw.SMembers(ctx, key).Result()
				}
				if err != nil {
					t.Fatal(err)
				}
				text := fmt.Sprint(stored)
				if strings.Contains(text, transcriptCanary) || strings.Contains(text, lanePasscode) {
					t.Fatalf("Redis key %q still holds conversation text or the passcode", key)
				}
			}
		})
	}
}

// The delete is scoped: an unrelated job type on the same stream is kept, and
// an acknowledgment with nothing pending deletes nothing.
func TestSessionTranscriptReadAckScope(t *testing.T) {
	queue := "jobs:v1:shell:org_org:node:42"
	_, source, raw := setupWorkerIntegration(t, queue, 3)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id := enqueueTestJob(t, raw, queue, map[string]any{"jobId": "t", "type": JobTypeSessionTranscriptRead, "payload": `{}`})
	if err := source.Client().AckSessionTranscriptReadJob(ctx, queue, id); err != nil {
		t.Fatal(err)
	}
	if rows, err := raw.XRange(ctx, queue, id, id).Result(); err != nil || len(rows) != 1 {
		t.Fatal("an acknowledgment with no pending delivery deleted the entry")
	}
	other := enqueueTestJob(t, raw, queue, map[string]any{"jobId": "o", "type": JobTypeShellCommand, "payload": `{}`})
	if err := source.Client().AckSessionTranscriptReadJob(ctx, queue, other); err != nil {
		t.Fatal(err)
	}
	if rows, err := raw.XRange(ctx, queue, other, other).Result(); err != nil || len(rows) != 1 {
		t.Fatal("a different job type was deleted")
	}
}

// API mode has no direct Redis access, so the node can only acknowledge through
// the proxy route, exactly as for FILE_FETCH and LANE_OPERATION. The node sends
// the message coordinates and nothing from the request or the answer, and its
// failure status never reflects the cursor or the passcode. Deleting the entry
// is the proxy's part of the contract; the node cannot do it here.
func TestSessionTranscriptReadAPIModeAcknowledgesWithoutContent(t *testing.T) {
	const cursor = "t1.123456.l.deadbeef"
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		var data any
		_ = json.NewDecoder(request.Body).Decode(&data)
		mu.Lock()
		bodies = append(bodies, request.URL.Path+" "+fmt.Sprint(data))
		mu.Unlock()
		fmt.Fprint(w, `{"acknowledged":true}`)
	}))
	defer srv.Close()
	source := NewAPISource(APISourceConfig{QueueName: laneQueue, ConsumerGroup: "workers"})
	source.client = redisapi.NewClient(redisapi.ClientConfig{BaseURL: srv.URL, Token: "synthetic-device"})
	job := &Job{ID: "t-1", Type: JobTypeSessionTranscriptRead, MessageID: "1-0", SourceQueue: laneQueue,
		Payload: map[string]any{"lane": "lane-a", "cursor": cursor, "passcode": lanePasscode}}
	failure := errors.New("refused " + cursor + " " + lanePasscode + " " + transcriptCanary)
	if err := source.Fail(context.Background(), job, failure, map[string]any{"reason": "session_not_bound"}); err != nil {
		t.Fatal(err)
	}
	if err := source.Ack(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(bodies, "\n")
	for _, secret := range []string{cursor, lanePasscode} {
		if strings.Contains(joined, secret) {
			t.Fatalf("API traffic carries %q", secret)
		}
	}
	acks := 0
	for _, body := range bodies {
		if strings.HasPrefix(body, "/api/fabric/redis/jobs/acknowledge ") {
			acks++
			if !strings.Contains(body, "1-0") || strings.Contains(body, "lane-a") {
				t.Fatalf("acknowledge body %q", body)
			}
		}
	}
	if acks != 2 {
		t.Fatalf("acknowledged %d times", acks)
	}
}
