package worker

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestWorkerJobRenderingOmitsCobrowseTypedText(t *testing.T) {
	for _, tc := range []struct{ action, field, secret string }{
		{"type", "text", "SYNTHETIC-TYPED-SECRET-2053"},
		{"key", "key", "Ω"},
	} {
		t.Run(tc.action, func(t *testing.T) {
			job := Job{ID: "fixture", Type: JobTypeCobrowseSession,
				Payload:    map[string]any{"action": tc.action, tc.field: tc.secret, "session_id": "synthetic-session"},
				RawPayload: []byte(tc.secret),
			}
			encoded, err := json.Marshal(job)
			if err != nil {
				t.Fatal(err)
			}
			for _, rendered := range []string{string(encoded), fmt.Sprintf("%v", job), fmt.Sprintf("%+v", job)} {
				if strings.Contains(rendered, tc.secret) {
					t.Fatalf("worker job rendering retained input content: %q", rendered)
				}
			}
		})
	}
}
