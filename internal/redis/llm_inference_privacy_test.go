package redis

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// A worker that dead-letters an llm_inference job after its caller is gone
// writes no copy of the conversation (aceteam-ai/aceteam#16052).
func TestLLMInferenceDeadLetterKeepsNoConversation(t *testing.T) {
	const secret = "SYNTHETIC-CONVERSATION-16052"
	_, client, raw := setupMiniredis(t)
	job := &Job{
		JobID: "fixture", Type: "llm_inference", MessageID: "1-0",
		Payload: map[string]any{
			"model": "m", "backend": "vllm",
			"messages": []any{map[string]any{"role": "user", "content": secret}},
			"prompt":   secret,
		},
		RawPayload: []byte(secret), RawData: map[string]any{"payload": secret},
	}
	for _, move := range []func() error{
		func() error { return client.MoveToDLQ(context.Background(), job, "exceeded") },
		func() error {
			return client.MoveToDLQFromQueue(context.Background(), "jobs:v1:integration-test", job, "exceeded")
		},
	} {
		if err := move(); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := raw.XRange(context.Background(), "dlq:v1:integration-test", "-", "+").Result()
	if err != nil || len(entries) != 2 {
		t.Fatalf("dead-letter entries missing: %v %d", err, len(entries))
	}
	for _, e := range entries {
		if strings.Contains(fmt.Sprint(e.Values), secret) {
			t.Fatalf("dead-letter entry kept the conversation: %v", e.Values)
		}
		if !strings.Contains(fmt.Sprint(e.Values["payload"]), `"model":"m"`) {
			t.Fatalf("dead-letter entry lost the routing fields: %v", e.Values["payload"])
		}
	}
	encoded, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	for _, rendered := range []string{string(encoded), fmt.Sprintf("%v", job), fmt.Sprintf("%+v", job)} {
		if strings.Contains(rendered, secret) {
			t.Fatal("job rendering kept the conversation")
		}
	}
}
