package heartbeat

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/redisapi"
)

func TestDetectBackendRefusal(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name       string
		marker     *Marker
		wantOK     bool
		wantStatus int
	}{
		{
			name: "weeks of typed 403 while still attempting is a refusal",
			marker: &Marker{
				LastSuccessAt:           now.Add(-582 * time.Hour),
				LastAttemptAt:           now.Add(-10 * time.Second),
				ConsecutiveFailures:     500,
				LastAuthorizationStatus: http.StatusForbidden,
				LastError:               "POST /api/fabric/redis/streams/add request denied (HTTP 403)",
			},
			wantOK:     true,
			wantStatus: http.StatusForbidden,
		},
		{
			name: "older marker with only the error string still classifies",
			marker: &Marker{
				LastSuccessAt:       now.Add(-48 * time.Hour),
				LastAttemptAt:       now.Add(-10 * time.Second),
				ConsecutiveFailures: 50,
				LastError:           "failed to add to durable stream: POST /x request denied (HTTP 403)",
			},
			wantOK:     true,
			wantStatus: http.StatusForbidden,
		},
		{
			name: "short refusal is not yet a headline",
			marker: &Marker{
				LastSuccessAt:           now.Add(-10 * time.Minute),
				LastAttemptAt:           now.Add(-10 * time.Second),
				ConsecutiveFailures:     3,
				LastAuthorizationStatus: http.StatusForbidden,
			},
			wantOK: false,
		},
		{
			name: "a recovered success is not a current refusal",
			marker: &Marker{
				LastSuccessAt:           now.Add(-time.Second),
				LastAttemptAt:           now.Add(-time.Second),
				LastAuthorizationStatus: http.StatusForbidden,
			},
			wantOK: false,
		},
		{
			name: "non-authorization failures are not refusals",
			marker: &Marker{
				LastSuccessAt:       now.Add(-48 * time.Hour),
				LastAttemptAt:       now.Add(-10 * time.Second),
				ConsecutiveFailures: 50,
				LastError:           "dial tcp: connection refused",
			},
			wantOK: false,
		},
		{
			name: "one isolated 403 is not a long-running refusal",
			marker: &Marker{
				LastSuccessAt:           now.Add(-48 * time.Hour),
				LastAttemptAt:           now.Add(-10 * time.Second),
				ConsecutiveFailures:     1,
				LastAuthorizationStatus: http.StatusForbidden,
			},
			wantOK: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := DetectBackendRefusal(tt.marker, now)
			if ok != tt.wantOK {
				t.Fatalf("DetectBackendRefusal() ok = %v, want %v", ok, tt.wantOK)
			}
			if ok && got.StatusCode != tt.wantStatus {
				t.Fatalf("status = %d, want %d", got.StatusCode, tt.wantStatus)
			}
			if ok {
				for _, want := range []string{"revoked or unverified device credential", "membership removed", "archived server-side", "citadel logout && citadel init"} {
					if text := got.AlertMessage(); !contains(text, want) {
						t.Fatalf("alert lacks %q: %q", want, text)
					}
				}
			}
		})
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestRecordFailurePersistsTypedAuthorizationRefusal(t *testing.T) {
	dir := t.TempDir()
	at := time.Now().UTC().Truncate(time.Second)
	denied := &redisapi.AuthorizationError{StatusCode: http.StatusForbidden}
	if err := RecordFailure(dir, at, fmt.Errorf("outer: %w", denied)); err != nil {
		t.Fatalf("RecordFailure: %v", err)
	}
	m := LoadMarker(dir)
	if m.LastAuthorizationStatus != http.StatusForbidden {
		t.Fatalf("LastAuthorizationStatus = %d, want 403", m.LastAuthorizationStatus)
	}
	if m.FailureSince.IsZero() {
		t.Fatal("FailureSince was not recorded")
	}
	if err := RecordSuccess(dir, at.Add(time.Second)); err != nil {
		t.Fatalf("RecordSuccess: %v", err)
	}
	m = LoadMarker(dir)
	if m.LastAuthorizationStatus != 0 || !m.FailureSince.IsZero() {
		t.Fatalf("success did not clear refusal state: %+v", m)
	}
}
