package worker

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestWorkerJobRenderingOmitsCobrowseTypedText(t *testing.T) {
	const secret = "SYNTHETIC-TYPED-SECRET-2053"
	job := Job{ID: "fixture", Type: JobTypeCobrowseSession,
		Payload:    map[string]any{"action": "type", "text": secret, "session_id": "synthetic-session"},
		RawPayload: []byte(secret),
	}
	encoded, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	for _, rendered := range []string{string(encoded), fmt.Sprintf("%v", job), fmt.Sprintf("%+v", job)} {
		if strings.Contains(rendered, secret) {
			t.Fatal("worker job rendering retained typed content")
		}
	}
}
