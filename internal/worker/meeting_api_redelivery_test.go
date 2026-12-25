package worker

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/meetingpolicy"
	"github.com/aceteam-ai/citadel-cli/internal/redisapi"
)

// consumeMeetingViaProxy fetches one MEETING_JOIN through a fake Redis API
// proxy whose message carries the given message-level fields (#1525).
func consumeMeetingViaProxy(t *testing.T, extra string) *Job {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/fabric/redis/jobs/consume" {
			t.Errorf("unexpected service call %s", r.URL.Path)
		}
		fmt.Fprint(w, `{"messages":[{"id":"1-0"`+extra+`,"data":{"jobId":"synthetic-meeting","type":"MEETING_JOIN","payload":"{}"}}]}`)
	}))
	t.Cleanup(srv.Close)
	source := NewAPISource(APISourceConfig{BaseURL: srv.URL, Token: "test-only", QueueNames: []string{"q"}})
	source.client = redisapi.NewClient(redisapi.ClientConfig{BaseURL: srv.URL, Token: "test-only"})
	t.Cleanup(func() { _ = source.Close() })
	job, err := source.nextSingle(context.Background(), "q", 1)
	if err != nil || job == nil {
		t.Fatalf("consume failed: job=%v err=%v", job, err)
	}
	return job
}

// An API-mode MEETING_JOIN the proxy reports as redelivered is refused
// terminally without running the handler; a first delivery runs; a proxy
// that omits (or garbles) the count fails open and the meeting runs.
func TestAPIModeMeetingRedeliveryGuard(t *testing.T) {
	cases := []struct {
		name     string
		extra    string
		attempts int
		runs     bool
	}{
		{"redelivered", `,"deliveryCount":2`, 2, false},
		{"first delivery", `,"deliveryCount":1`, 1, true},
		{"proxy omits field", ``, 0, true},
		{"proxy sends null", `,"deliveryCount":null`, 0, true},
		{"proxy sends garbage", `,"deliveryCount":"many"`, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			meetingTestEnvironment(t)
			job := consumeMeetingViaProxy(t, tc.extra)
			if job.Metadata.Attempts != tc.attempts || job.Metadata.MaxAttempts != 0 {
				t.Fatalf("attempts=%d max=%d, want %d and 0", job.Metadata.Attempts, job.Metadata.MaxAttempts, tc.attempts)
			}
			var called atomic.Bool
			h := meetingTimingHandler{profile: meetingpolicy.Default(), run: func(context.Context, *Job, StreamWriter) (*JobResult, error) {
				called.Store(true)
				return &JobResult{Status: JobStatusSuccess}, nil
			}}
			mock := NewMockJobSource("fake", nil)
			r := NewRunner(mock, []JobHandler{h}, RunnerConfig{})
			r.executeJob(context.Background(), job, &MockStreamWriter{}, time.Now(), false, 0)
			if called.Load() != tc.runs {
				t.Fatalf("handler ran=%v, want %v", called.Load(), tc.runs)
			}
			if !tc.runs && (len(mock.FailedJobs()) != 1 || len(mock.NackedJobs()) != 0) {
				t.Fatal("redelivered API meeting was not failed terminally")
			}
		})
	}
}

// The count never enables a retry: MaxAttempts stays 0, so willRetry keeps
// its "no signal" answer for every API-mode job.
func TestAPIModeDeliveryCountDoesNotChangeRetrySignal(t *testing.T) {
	job := consumeMeetingViaProxy(t, `,"deliveryCount":1`)
	if willRetry(job) {
		t.Fatal("proxy delivery count changed the retry signal")
	}
}
