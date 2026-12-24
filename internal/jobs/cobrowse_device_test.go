package jobs

import (
	"strings"
	"testing"
)

func TestCobrowseSessionDevicePayloadValidation(t *testing.T) {
	for _, tc := range []struct {
		payload map[string]string
		want    string
	}{
		{map[string]string{"action": "set_device", "device": "iphone"}, "session_id"},
		{map[string]string{"action": "set_device", "session_id": "cb-missing"}, "device must be"},
		{map[string]string{"action": "set_device", "session_id": "cb-missing", "device": "watch"}, "device must be"},
		{map[string]string{"action": "set_device", "session_id": "cb-missing", "device": "iphone"}, "no such browser session"},
		{map[string]string{"action": "screenshot", "session_id": "cb-missing", "full_page": "yes"}, "full_page"},
		{map[string]string{"action": "screenshot", "session_id": "cb-missing", "full_page": "true"}, "no such browser session"},
	} {
		if _, err := runSession(t, tc.payload); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v = %v, want %q", tc.payload, err, tc.want)
		}
	}
}
