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
				FailureSince:            now.Add(-582 * time.Hour),
				LastAttemptAt:           now.Add(-10 * time.Second),
				ConsecutiveFailures:     500,
				LastAuthorizationStatus: http.StatusForbidden,
				LastError:               "POST /api/fabric/redis/streams/add request denied (HTTP 403)",
			},
			wantOK:     true,
			wantStatus: http.StatusForbidden,
		},
		{
			// Worker stopped or machine asleep for days (old last success),
			// then restarted and hit two quick 403s: the current failure run
			// is seconds long, so no re-enroll alert yet.
			name: "restart after long idle with a fresh refusal run is not a refusal",
			marker: &Marker{
				LastSuccessAt:           now.Add(-72 * time.Hour),
				FailureSince:            now.Add(-40 * time.Second),
				LastAttemptAt:           now.Add(-10 * time.Second),
				ConsecutiveFailures:     2,
				LastAuthorizationStatus: http.StatusForbidden,
				LastError:               "POST /api/fabric/redis/streams/add request denied (HTTP 403)",
			},
			wantOK: false,
		},
		{
			name: "refusal run just past one hour is a refusal even with a recent-ish success",
			marker: &Marker{
				LastSuccessAt:           now.Add(-61 * time.Minute),
				FailureSince:            now.Add(-61 * time.Minute),
				LastAttemptAt:           now.Add(-10 * time.Second),
				ConsecutiveFailures:     120,
				LastAuthorizationStatus: http.StatusUnauthorized,
			},
			wantOK:     true,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name: "never succeeded and refused for hours is a refusal",
			marker: &Marker{
				FailureSince:            now.Add(-3 * time.Hour),
				LastAttemptAt:           now.Add(-10 * time.Second),
				ConsecutiveFailures:     360,
				LastAuthorizationStatus: http.StatusForbidden,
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

// TestDetectBackendRefusalAgeIsFailureRun pins that the reported Age is the
// current failure run, not the time since the last success.
func TestDetectBackendRefusalAgeIsFailureRun(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	m := &Marker{
		LastSuccessAt:           now.Add(-72 * time.Hour),
		FailureSince:            now.Add(-2 * time.Hour),
		LastAttemptAt:           now.Add(-10 * time.Second),
		ConsecutiveFailures:     240,
		LastAuthorizationStatus: http.StatusForbidden,
	}
	got, ok := DetectBackendRefusal(m, now)
	if !ok {
		t.Fatal("DetectBackendRefusal() ok = false, want true")
	}
	if got.Age != 2*time.Hour {
		t.Fatalf("Age = %s, want 2h0m0s (the failure run, not time since last success)", got.Age)
	}
}

// TestRecordFailureRestartsRunAfterIdle pins the idle-then-restart case end to
// end through the marker writer: a node whose last success is days old, which
// was already failing before the worker stopped, restarts and records two
// quick 403s. The gap since the previous attempt ends the old run, so the new
// run is seconds long and no re-enroll alert fires.
func TestRecordFailureRestartsRunAfterIdle(t *testing.T) {
	dir := t.TempDir()
	base := time.Now().UTC().Truncate(time.Second)
	denied := &redisapi.AuthorizationError{StatusCode: http.StatusForbidden}

	if err := RecordSuccess(dir, base.Add(-72*time.Hour)); err != nil {
		t.Fatalf("RecordSuccess: %v", err)
	}
	// One failure right before the worker stopped.
	if err := RecordFailure(dir, base.Add(-71*time.Hour), denied); err != nil {
		t.Fatalf("RecordFailure: %v", err)
	}
	// Restart after a long idle: two quick refusals.
	restart := base.Add(-40 * time.Second)
	if err := RecordFailure(dir, restart, denied); err != nil {
		t.Fatalf("RecordFailure: %v", err)
	}
	if err := RecordFailure(dir, base.Add(-10*time.Second), denied); err != nil {
		t.Fatalf("RecordFailure: %v", err)
	}
	m := LoadMarker(dir)
	if !m.FailureSince.Equal(restart) {
		t.Fatalf("FailureSince = %s, want the restart time %s", m.FailureSince, restart)
	}
	if got, ok := DetectBackendRefusal(m, base); ok {
		t.Fatalf("DetectBackendRefusal() = %+v, want no refusal after an idle restart", got)
	}

	// A continuous run (attempts every 30s) keeps its start.
	dir2 := t.TempDir()
	start := base.Add(-90 * time.Minute)
	for at := start; !at.After(base); at = at.Add(30 * time.Second) {
		if err := RecordFailure(dir2, at, denied); err != nil {
			t.Fatalf("RecordFailure: %v", err)
		}
	}
	m2 := LoadMarker(dir2)
	if !m2.FailureSince.Equal(start) {
		t.Fatalf("continuous run FailureSince = %s, want %s", m2.FailureSince, start)
	}
	if _, ok := DetectBackendRefusal(m2, base); !ok {
		t.Fatal("DetectBackendRefusal() ok = false for a 90 minute continuous refusal run, want true")
	}
}
