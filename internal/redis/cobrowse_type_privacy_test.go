package redis

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestCobrowseTypedTextNeverEntersDeadLetterOrJobRendering(t *testing.T) {
	const secret = "SYNTHETIC-TYPED-SECRET-2053"
	_, client, raw := setupMiniredis(t)
	job := &Job{
		JobID: "fixture", Type: "COBROWSE_SESSION",
		Payload:    map[string]any{"action": "type", "text": secret, "session_id": "synthetic-session"},
		RawPayload: []byte(secret), RawData: map[string]any{"payload": secret},
	}
	if err := client.MoveToDLQ(context.Background(), job, "failed: "+secret); err != nil {
		t.Fatal(err)
	}
	entries, err := raw.XRange(context.Background(), "dlq:v1:integration-test", "-", "+").Result()
	if err != nil || len(entries) != 1 {
		t.Fatalf("dead-letter entry missing: %v", err)
	}
	for _, field := range entries[0].Values {
		if strings.Contains(fmt.Sprint(field), secret) {
			t.Fatal("dead-letter entry retained typed content")
		}
	}
	encoded, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	for _, rendered := range []string{string(encoded), fmt.Sprintf("%v", job), fmt.Sprintf("%+v", job)} {
		if strings.Contains(rendered, secret) {
			t.Fatal("job rendering retained typed content")
		}
	}
}
