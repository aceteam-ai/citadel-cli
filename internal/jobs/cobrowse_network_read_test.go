package jobs

import (
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

func TestParseNetworkRead(t *testing.T) {
	id, since, limit, err := parseNetworkRead(map[string]string{"session_id": "s", "since_seq": "12", "limit": "3"})
	if err != nil || id != "s" || since != 12 || limit != 3 {
		t.Fatalf("got %q %d %d %v", id, since, limit, err)
	}
	if _, since, limit, err = parseNetworkRead(map[string]string{"session_id": "s"}); err != nil || since != 0 || limit != platform.DefaultNetworkReadLimit {
		t.Fatalf("defaults: %d %d %v", since, limit, err)
	}
	for _, bad := range []map[string]string{
		{}, {"session_id": "s", "since_seq": "-1"}, {"session_id": "s", "since_seq": "x"},
		{"session_id": "s", "limit": "0"}, {"session_id": "s", "limit": "1.5"},
	} {
		if _, _, _, err := parseNetworkRead(bad); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
}
