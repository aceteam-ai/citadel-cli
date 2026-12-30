package service

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

type stateRecorder struct {
	mu     sync.Mutex
	states []scmState
}

func (r *stateRecorder) report(s scmState) {
	r.mu.Lock()
	r.states = append(r.states, s)
	r.mu.Unlock()
}

func (r *stateRecorder) snapshot() []scmState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]scmState(nil), r.states...)
}

// TestServiceLoopStopRunsGracefulShutdownOnce pins that an SCM Stop starts the
// worker's graceful shutdown exactly once, reports StopPending, and that the
// loop returns the worker's own exit code when it finishes.
func TestServiceLoopStopRunsGracefulShutdownOnce(t *testing.T) {
	requests := make(chan scmRequest)
	release := make(chan struct{})
	var stops int
	var mu sync.Mutex
	stop := func() {
		mu.Lock()
		stops++
		first := stops == 1
		mu.Unlock()
		if first {
			close(release)
		}
	}
	run := func() int { <-release; return 0 }
	rec := &stateRecorder{}

	result := make(chan int, 1)
	go func() { result <- serviceLoop(requests, run, stop, rec.report) }()

	requests <- scmInterrogate
	requests <- scmStop
	// A second Stop may race the worker's exit; either way it must not
	// call stop again.
	select {
	case requests <- scmStop:
	case <-time.After(50 * time.Millisecond):
	}

	select {
	case code := <-result:
		if code != 0 {
			t.Fatalf("exit code %d, want 0", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("loop did not return after the worker exited")
	}
	mu.Lock()
	defer mu.Unlock()
	if stops != 1 {
		t.Fatalf("stop called %d times, want 1", stops)
	}
	got := rec.snapshot()
	want := []scmState{scmStartPending, scmRunning, scmRunning, scmStopPending}
	if len(got) != len(want) {
		t.Fatalf("states %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("states %v, want %v", got, want)
		}
	}
}

// TestServiceLoopReturnsWorkerExitCode pins that a worker that exits on its
// own ends the service with its exit code, so a non-zero exit reaches the SCM
// as a failure.
func TestServiceLoopReturnsWorkerExitCode(t *testing.T) {
	requests := make(chan scmRequest)
	stop := func() { t.Error("stop called without a Stop request") }
	code := serviceLoop(requests, func() int { return 75 }, stop, func(scmState) {})
	if code != 75 {
		t.Fatalf("exit code %d, want 75", code)
	}
}

func TestServiceLoopToleratesClosedRequests(t *testing.T) {
	requests := make(chan scmRequest)
	close(requests)
	release := make(chan struct{})
	go func() { time.Sleep(20 * time.Millisecond); close(release) }()
	code := serviceLoop(requests, func() int { <-release; return 3 }, func() {}, func(scmState) {})
	if code != 3 {
		t.Fatalf("exit code %d, want 3", code)
	}
}

// TestRaiseUntilDeliveredRetriesAnEarlyStop pins that a Stop raised before the
// worker listens is retried until a listener takes it.
func TestRaiseUntilDeliveredRetriesAnEarlyStop(t *testing.T) {
	calls := 0
	raise := func() int {
		calls++
		if calls < 3 {
			return 0
		}
		return 1
	}
	raiseUntilDelivered(raise, make(chan struct{}), time.Millisecond)
	if calls != 3 {
		t.Fatalf("raised %d times, want 3", calls)
	}
}

func TestRaiseUntilDeliveredStopsWhenDone(t *testing.T) {
	done := make(chan struct{})
	close(done)
	calls := 0
	raiseUntilDelivered(func() int { calls++; return 0 }, done, time.Hour)
	if calls != 1 {
		t.Fatalf("raised %d times, want 1", calls)
	}
}

type scmFakeClock struct{ t time.Time }

func (c *scmFakeClock) now() time.Time        { return c.t }
func (c *scmFakeClock) sleep(d time.Duration) { c.t = c.t.Add(d) }

func TestWaitForRunningSucceedsOnceRunning(t *testing.T) {
	clk := &scmFakeClock{t: time.Unix(0, 0)}
	calls := 0
	query := func() (*ServiceStatus, error) {
		calls++
		return &ServiceStatus{Installed: true, Running: calls >= 3}, nil
	}
	if err := waitForRunning(query, 30*time.Second, time.Second, clk.now, clk.sleep); err != nil {
		t.Fatalf("waitForRunning: %v", err)
	}
	if calls != 3 {
		t.Fatalf("queried %d times, want 3", calls)
	}
}

// TestWaitForRunningFailsWhenTheServiceNeverRuns pins that install reports a
// service stuck in START_PENDING (the error 1053 case) as a failure.
func TestWaitForRunningFailsWhenTheServiceNeverRuns(t *testing.T) {
	clk := &scmFakeClock{t: time.Unix(0, 0)}
	query := func() (*ServiceStatus, error) { return &ServiceStatus{Installed: true}, nil }
	err := waitForRunning(query, 10*time.Second, time.Second, clk.now, clk.sleep)
	if err == nil || !strings.Contains(err.Error(), "RUNNING") {
		t.Fatalf("err = %v, want a not-running failure", err)
	}
}

func TestWaitForRunningReportsTheLastQueryError(t *testing.T) {
	clk := &scmFakeClock{t: time.Unix(0, 0)}
	boom := errors.New("query failed")
	query := func() (*ServiceStatus, error) { return nil, boom }
	if err := waitForRunning(query, 3*time.Second, time.Second, clk.now, clk.sleep); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
}
