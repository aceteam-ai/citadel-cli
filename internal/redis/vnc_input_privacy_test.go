package redis

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestVNCDesktopInputNeverEntersDeadLetterOrJobRendering(t *testing.T) {
	for _, tc := range []struct {
		name, kind, field, secret string
	}{
		{"type", "VNC_TYPE", "text", "SYNTHETIC-VNC-TEXT-SECRET-2062"},
		{"actions", "VNC_ACTIONS", "actions", `[{"type":"type","text":"SYNTHETIC-VNC-TEXT-SECRET-2062"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, client, raw := setupMiniredis(t)
			job := &Job{
				JobID: "fixture", Type: tc.kind,
				Payload:    map[string]any{tc.field: tc.secret, "session_id": "synthetic-session"},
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
					t.Fatalf("dead-letter entry retained desktop input: %v", field)
				}
			}
			encoded, err := json.Marshal(job)
			if err != nil {
				t.Fatal(err)
			}
			for _, rendered := range []string{string(encoded), fmt.Sprintf("%v", job), fmt.Sprintf("%+v", job)} {
				if strings.Contains(rendered, tc.secret) {
					t.Fatal("job rendering retained desktop input")
				}
			}
		})
	}
}
