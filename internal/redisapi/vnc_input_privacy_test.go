package redisapi

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestVNCDesktopInputNeverEntersJobRendering(t *testing.T) {
	const secret = "SYNTHETIC-VNC-TEXT-SECRET-2062"
	for _, tc := range []struct {
		name string
		job  Job
	}{
		{"type", Job{JobID: "fixture", Type: "VNC_TYPE",
			Payload: map[string]any{"text": secret}, RawPayload: []byte(secret), RawData: map[string]any{"payload": secret}}},
		{"actions", Job{JobID: "fixture", Type: "VNC_ACTIONS",
			Payload:    map[string]any{"actions": `[{"type":"type","text":"` + secret + `"}]`},
			RawPayload: []byte(secret), RawData: map[string]any{"payload": secret}}},
		{"actions-non-string", Job{JobID: "fixture", Type: "VNC_ACTIONS",
			Payload:    map[string]any{"actions": []any{map[string]any{"type": "type", "text": secret}}},
			RawPayload: []byte(secret), RawData: map[string]any{"payload": secret}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := json.Marshal(tc.job)
			if err != nil {
				t.Fatal(err)
			}
			for _, rendered := range []string{string(encoded), fmt.Sprintf("%v", tc.job), fmt.Sprintf("%+v", tc.job)} {
				if strings.Contains(rendered, secret) {
					t.Fatalf("redisapi job rendering retained desktop input: %q", rendered)
				}
			}
		})
	}
}
