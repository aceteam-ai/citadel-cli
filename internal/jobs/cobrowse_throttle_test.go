package jobs

import (
	"strings"
	"testing"
)

func TestSetThrottlePayloadValidation(t *testing.T) {
	for _, payload := range []map[string]string{
		{"preset": "offline"},
		{"session_id": "cb-missing"},
		{"session_id": "cb-missing", "preset": "5g"},
	} {
		payload["action"] = CobrowseSessionActionSetThrottle
		if _, err := runSession(t, payload); err == nil || !strings.Contains(err.Error(), "preset") {
			t.Errorf("%v: %v", payload, err)
		}
	}
}
