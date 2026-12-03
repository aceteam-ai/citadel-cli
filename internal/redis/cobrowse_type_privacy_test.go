package redis

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestCobrowseTypedTextNeverEntersDeadLetterOrJobRendering(t *testing.T) {
	for _, tc := range []struct{ action, field, secret string }{
		{"type", "text", "SYNTHETIC-TYPED-SECRET-2053"},
		{"key", "key", "Ω"},
	} {
		t.Run(tc.action, func(t *testing.T) {
			_, client, raw := setupMiniredis(t)
			job := &Job{
				JobID: "fixture", Type: "COBROWSE_SESSION",
				Payload:    map[string]any{"action": tc.action, tc.field: tc.secret, "session_id": "synthetic-session"},
				RawPayload: []byte(tc.secret), RawData: map[string]any{"payload": tc.secret},
			}
			if err := client.MoveToDLQ(context.Background(), job, "failed: "+tc.secret); err != nil {
				t.Fatal(err)
			}
			entries, err := raw.XRange(context.Background(), "dlq:v1:integration-test", "-", "+").Result()
			if err != nil || len(entries) != 1 {
				t.Fatalf("dead-letter entry missing: %v", err)
			}
			for _, field := range entries[0].Values {
				if strings.Contains(fmt.Sprint(field), tc.secret) {
					t.Fatalf("dead-letter entry retained input content: %v", field)
				}
			}
			encoded, err := json.Marshal(job)
			if err != nil {
				t.Fatal(err)
			}
			for _, rendered := range []string{string(encoded), fmt.Sprintf("%v", job), fmt.Sprintf("%+v", job)} {
				if strings.Contains(rendered, tc.secret) {
					t.Fatal("job rendering retained input content")
				}
			}
		})
	}
}
