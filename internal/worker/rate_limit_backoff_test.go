package worker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/redisapi"
)

// rateLimitedOnceSource fails its first poll with a typed 429 and records when
// each poll happened.
type rateLimitedOnceSource struct {
	*MockJobSource
	retryAfter time.Duration
	mu         sync.Mutex
	polls      []time.Time
}

func (s *rateLimitedOnceSource) Next(ctx context.Context) (*Job, error) {
	s.mu.Lock()
	s.polls = append(s.polls, time.Now())
	n := len(s.polls)
	s.mu.Unlock()
	if n == 1 {
		return nil, &redisapi.RateLimitError{StatusCode: 429, Message: "Rate limit exceeded", RetryAfter: s.retryAfter}
	}
	return nil, nil
}

func (s *rateLimitedOnceSource) pollTimes() []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Time(nil), s.polls...)
}

func TestRunnerConsumeWaitsRetryAfterOn429(t *testing.T) {
	// Retry-After 2s is above the 1s default backoff, so only honoring the
	// hint (not the exponential schedule) can produce a >=2s gap.
	src := &rateLimitedOnceSource{MockJobSource: NewMockJobSource("test", nil), retryAfter: 2 * time.Second}
	runner := NewRunner(src, nil, RunnerConfig{WorkerID: "w", MaxConcurrency: 1})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { runner.Run(ctx); close(done) }()

	deadline := time.After(4 * time.Second)
	for len(src.pollTimes()) < 2 {
		select {
		case <-deadline:
			t.Fatal("consume never polled again after the 429")
		case <-time.After(20 * time.Millisecond):
		}
	}
	cancel()
	<-done

	polls := src.pollTimes()
	if gap := polls[1].Sub(polls[0]); gap < 2*time.Second {
		t.Fatalf("consume polled again after %s, want at least Retry-After (2s)", gap)
	}
}

func TestFetchBackoffClampsRetryAfter(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	cases := []struct {
		name string
		err  error
		want time.Duration
		next time.Duration
	}{
		{"floor hint", &redisapi.RateLimitError{RetryAfter: 10 * time.Millisecond}, time.Second, 4 * time.Second},
		{"missing hint uses schedule", &redisapi.RateLimitError{}, 4 * time.Second, 8 * time.Second},
		{"within bounds", &redisapi.RateLimitError{RetryAfter: 7 * time.Second}, 7 * time.Second, 4 * time.Second},
		{"cap", &redisapi.RateLimitError{RetryAfter: 24 * time.Hour}, 30 * time.Second, 4 * time.Second},
		{"reset_at fallback", &redisapi.RateLimitError{ResetAt: now.Add(5 * time.Second)}, 5 * time.Second, 4 * time.Second},
		{"other error keeps schedule", context.DeadlineExceeded, 4 * time.Second, 8 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, next := fetchBackoff(tc.err, 4*time.Second, now)
			if got != tc.want || next != tc.next {
				t.Fatalf("fetchBackoff = %s,%s want %s,%s", got, next, tc.want, tc.next)
			}
		})
	}
}

// A bodyless 429 has no positive hint; without a growing schedule the loop
// would pin at the one-second floor forever (citadel-cli#1690). The simulated
// clock keeps this deterministic and asserts the bounds on values, not sleep
// timing.
func TestFetchBackoffHintless429UsesBoundedExponentialSchedule(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	wantWait := []time.Duration{
		time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second,
		16 * time.Second, 30 * time.Second, 30 * time.Second,
	}
	wantNext := []time.Duration{
		2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second,
		30 * time.Second, 30 * time.Second, 30 * time.Second,
	}
	backoff := time.Second
	for i := range wantWait {
		wait, next := fetchBackoff(&redisapi.RateLimitError{}, backoff, now)
		if wait != wantWait[i] || next != wantNext[i] {
			t.Fatalf("hintless response %d: wait,next = %s,%s want %s,%s", i, wait, next, wantWait[i], wantNext[i])
		}
		backoff = next
	}

	// The server-hint path still wins and leaves the grown schedule untouched.
	for _, tc := range []struct {
		name string
		rle  *redisapi.RateLimitError
		want time.Duration
	}{
		{"positive hint", &redisapi.RateLimitError{RetryAfter: 5 * time.Second}, 5 * time.Second},
		{"tiny hint floors", &redisapi.RateLimitError{RetryAfter: 10 * time.Millisecond}, time.Second},
		{"huge hint caps", &redisapi.RateLimitError{RetryAfter: 24 * time.Hour}, 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wait, next := fetchBackoff(tc.rle, backoff, now)
			if wait != tc.want || next != backoff {
				t.Fatalf("hinted response: wait,next = %s,%s want %s,%s", wait, next, tc.want, backoff)
			}
		})
	}
}

// Recovery: the consume loop resets its schedule to the floor when a poll
// succeeds, so a later hintless 429 starts growing again from one second.
func TestFetchBackoffHintless429RecoversAfterSuccess(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	backoff := time.Second
	for i := 0; i < 6; i++ {
		_, backoff = fetchBackoff(&redisapi.RateLimitError{}, backoff, now)
	}
	if backoff != rateLimitBackoffCap {
		t.Fatalf("schedule after a hintless streak = %s, want cap %s", backoff, rateLimitBackoffCap)
	}

	// Runner.Run resets this on every successful poll (same value, pinned here).
	backoff = rateLimitBackoffFloor
	wait, next := fetchBackoff(&redisapi.RateLimitError{}, backoff, now)
	if wait != time.Second || next != 2*time.Second {
		t.Fatalf("schedule after recovery: wait,next = %s,%s want 1s,2s", wait, next)
	}
}

func TestWorkerStateSurfacesRateLimitWindow(t *testing.T) {
	st := NewWorkerState()
	if snap := st.Snapshot(); snap.RateLimitedSince != nil || snap.LastRetryAfterSeconds != 0 {
		t.Fatal("rate-limit fields must be absent by default")
	}
	since := time.Now().Add(-5 * time.Second)
	open := true
	st.SetRateLimitSource(func() (time.Time, time.Duration, bool) { return since, 7 * time.Second, open })
	snap := st.Snapshot()
	if snap.RateLimitedSince == nil || !snap.RateLimitedSince.Equal(since) || snap.LastRetryAfterSeconds != 7 {
		t.Fatalf("window not surfaced: %+v", snap)
	}
	open = false
	if snap := st.Snapshot(); snap.RateLimitedSince != nil || snap.LastRetryAfterSeconds != 0 {
		t.Fatal("window must clear once requests succeed")
	}
}

func TestWorkerStateRateLimitSourceCanPublishWhileSnapshotsRun(t *testing.T) {
	state := NewWorkerState()
	since := time.Unix(100, 0)
	report := func() (time.Time, time.Duration, bool) { return since, 7 * time.Second, true }
	started := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		close(started)
		for i := 0; i < 10000; i++ {
			snap := state.Snapshot()
			if snap.RateLimitedSince != nil && (!snap.RateLimitedSince.Equal(since) || snap.LastRetryAfterSeconds != 7) {
				t.Error("snapshot has an inconsistent rate-limit report")
				return
			}
		}
	}()
	<-started
	for i := 0; i < 1000; i++ {
		state.SetRateLimitSource(report)
		runtime.Gosched()
	}
	<-done
}

func TestRunnerConsume429DoesNotLogResponseText(t *testing.T) {
	const marker = "synthetic-worker-response-canary"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/fabric/redis/ping" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Path != "/api/fabric/redis/jobs/consume" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"` + marker + `","retry_after":1}`))
	}))
	defer srv.Close()
	source := NewAPISource(APISourceConfig{BaseURL: srv.URL, Token: "synthetic-token", QueueName: "q", BlockMs: 1})
	var mu sync.Mutex
	var logs []string
	retried := make(chan struct{}, 1)
	runner := NewRunner(source, nil, RunnerConfig{WorkerID: "synthetic-worker", MaxConcurrency: 1, ActivityFn: func(_ string, message string) {
		mu.Lock()
		logs = append(logs, message)
		mu.Unlock()
		if strings.Contains(message, "Job fetch retrying") {
			select {
			case retried <- struct{}{}:
			default:
			}
		}
	}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { runner.Run(ctx); close(done) }()
	select {
	case <-retried:
	case <-time.After(3 * time.Second):
		cancel()
		<-done
		t.Fatal("runner did not exercise its consume retry log")
	}
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	for _, message := range logs {
		if strings.Contains(message, marker) {
			t.Fatal("consume response text reached worker activity log")
		}
	}
}
