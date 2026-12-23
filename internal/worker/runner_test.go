package worker

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/clockstate"
	jobhandlers "github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/update"
	"github.com/aceteam-ai/citadel-cli/internal/usage"
)

// MockJobSource is a test implementation of JobSource.
type MockJobSource struct {
	name          string
	jobs          []*Job
	jobIndex      int
	acked         []*Job
	nacked        []*Job
	failed        []*Job
	failedData    []map[string]any
	connected     bool
	closed        bool
	mu            sync.Mutex
	cancelledJobs map[string]bool

	// requeueOnNack, when true, simulates RedisSource's real redelivery
	// behavior (issue #826): a Nack'd job whose delivery-attempt metadata says
	// another attempt is still within budget (willRetry) is re-appended to the
	// queue with Attempts incremented, so Next() returns it again on a later
	// call within the same Run(). Default false preserves every pre-existing
	// test's exact behavior (a Nack'd job is never seen again).
	requeueOnNack bool
}

type clockFixtureHandler struct {
	run func(context.Context, *Job, StreamWriter) (*JobResult, error)
}

type clockOrderSource struct {
	*MockJobSource
	order  *[]string
	ackErr error
}

func (s clockOrderSource) Ack(ctx context.Context, j *Job) error {
	*s.order = append(*s.order, "ack")
	if s.ackErr != nil {
		return s.ackErr
	}
	return s.MockJobSource.Ack(ctx, j)
}

type clockOrderWriter struct {
	*clockCaptureWriter
	order *[]string
}

func (w clockOrderWriter) authenticatedWorkerControl(job *Job) bool { return job.control.matches(job) }

func (w clockOrderWriter) WriteEnd(out map[string]any) error {
	*w.order = append(*w.order, "end")
	return w.clockCaptureWriter.WriteEnd(out)
}

func TestRunnerClockSyntheticAndWorkerControlOrdering(t *testing.T) {
	for _, name := range []string{"warming", "workerControl", "workerControlAckRefusal"} {
		t.Run(name, func(t *testing.T) {
			order := []string{}
			base := NewMockJobSource("fixture", nil)
			source := clockOrderSource{MockJobSource: base, order: &order}
			if name == "workerControlAckRefusal" {
				source.ackErr = errors.New("synthetic ack failure")
			}
			job := controlJob("synthetic-terminal")
			if name == "warming" {
				job.Type = JobTypeLLMInference
			}
			var ns int64 = 100
			r := NewRunner(source, nil, RunnerConfig{NodeID: "758", ActivityFn: func(string, string) {}})
			r.wallNow = func() time.Time { return time.Unix(0, ns) }
			capture := &clockCaptureWriter{job: job}
			writer := clockOrderWriter{clockCaptureWriter: capture, order: &order}
			r.WithStreamWriterFactory(func(*Job) StreamWriter { return writer })
			_, stream, start := r.claimJob(context.Background(), job)
			ns = 200
			if name == "warming" {
				r.finishQueueWaitExceeded(context.Background(), job, stream, start)
			} else {
				r.finishWorkerControl(context.Background(), job, stream, NewMockJobHandler(JobTypeWorkerControl, false), &JobResult{Status: JobStatusSuccess, Output: map[string]any{"accepted": false}}, start, time.Now())
			}
			wantOrder := []string{"ack", "end"}
			if name == "warming" {
				wantOrder = []string{"end", "ack"}
			}
			if !reflect.DeepEqual(order, wantOrder) || len(capture.carriers) != 1 {
				t.Fatal("special-path event/ACK order changed", order)
			}
			if capture.carriers[0]["t_claim_wall_ns"] != "100" || capture.carriers[0]["t_done_wall_ns"] != "200" || capture.carriers[0]["clock_state"] != clockstate.Unknown {
				t.Fatal("synthetic carrier missing timing", capture.carriers)
			}
		})
	}
}

func TestRunnerClockSigningPreflightCarrierWithoutExecution(t *testing.T) {
	job := &Job{ID: "synthetic-signing-refusal", Type: JobTypeLLMInference, Payload: map[string]any{}}
	h := &declaringHandler{jobType: JobTypeLLMInference, caps: jobhandlers.JobCapabilities{WorkActions: []string{jobhandlers.WorkActionInference}, ReceiptOwner: jobhandlers.ReceiptOwnerRunner}, result: inferenceSuccess()}
	s := NewMockJobSource("fixture", nil)
	r := NewRunner(s, []JobHandler{h}, RunnerConfig{WorkReceiptSigner: fpErrSigner{}, ActivityFn: func(string, string) {}})
	var ns int64 = 100
	r.wallNow = func() time.Time { return time.Unix(0, ns) }
	w := &clockCaptureWriter{job: job}
	r.WithStreamWriterFactory(func(*Job) StreamWriter { return w })
	_, stream, start := r.claimJob(context.Background(), job)
	ns = 200
	if r.executeJob(context.Background(), job, stream, start, false, 0) {
		t.Fatal("preflight unexpectedly succeeded")
	}
	if len(w.carriers) != 1 || w.carriers[0]["t_done_wall_ns"] != "200" || len(s.FailedJobs()) != 1 || w.started {
		t.Fatal("preflight carrier/execution changed")
	}
}

func (h clockFixtureHandler) CanHandle(typ string) bool { return typ == "CLOCK_FIXTURE" }
func (h clockFixtureHandler) Execute(ctx context.Context, j *Job, w StreamWriter) (*JobResult, error) {
	return h.run(ctx, j, w)
}

type clockCaptureWriter struct {
	MockStreamWriter
	job      *Job
	carriers []map[string]any
	kinds    []string
}

func (w *clockCaptureWriter) WriteEnd(out map[string]any) error {
	w.carriers = append(w.carriers, w.job.clock.data(map[string]any{"result": out}, true))
	w.kinds = append(w.kinds, "end")
	return w.MockStreamWriter.WriteEnd(out)
}
func (w *clockCaptureWriter) WriteError(err error, recoverable bool) error {
	w.carriers = append(w.carriers, w.job.clock.data(map[string]any{"error": err.Error(), "recoverable": recoverable}, true))
	w.kinds = append(w.kinds, "error")
	return w.MockStreamWriter.WriteError(err, recoverable)
}
func (w *clockCaptureWriter) WriteCancelled(reason string) error {
	w.carriers = append(w.carriers, w.job.clock.data(map[string]any{"reason": reason}, true))
	w.kinds = append(w.kinds, "cancelled")
	return w.MockStreamWriter.WriteCancelled(reason)
}

func TestRunnerClockExistingTerminalAndRetrySemantics(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		status                   JobStatus
		err                      error
		earlyCancel, unsupported bool
		kind                     string
		ack, nack, fail          int
	}{
		{name: "success", status: JobStatusSuccess, kind: "end", ack: 1},
		{name: "nilSuccess", kind: "end", ack: 1},
		{name: "terminalFailure", status: JobStatusTerminalFailure, err: errors.New("synthetic"), kind: "error", fail: 1},
		{name: "lastAttemptError", err: errors.New("synthetic"), kind: "error", nack: 1},
		{name: "retryNoExtraEvent", status: JobStatusRetry, nack: 1},
		{name: "earlyCancel", earlyCancel: true, kind: "cancelled", ack: 1},
		{name: "handlerCancelledNoExtraEvent", status: JobStatusCancelled, ack: 1},
		{name: "unsupported", unsupported: true, kind: "error", fail: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := &Job{ID: "same-id", Type: "CLOCK_FIXTURE", Payload: map[string]any{}, Metadata: JobMetadata{MaxAttempts: 1}}
			if tc.unsupported {
				job.Type = "UNKNOWN_CLOCK_FIXTURE"
			}
			source := NewMockJobSource("fixture", nil)
			if tc.earlyCancel {
				source.SetCancelled(job.ID)
			}
			var now atomic.Int64
			now.Store(9007199254740993)
			var result *JobResult
			if tc.status != "" {
				result = &JobResult{Status: tc.status, Error: tc.err, Output: map[string]any{"synthetic": true}}
			}
			handler := clockFixtureHandler{func(context.Context, *Job, StreamWriter) (*JobResult, error) {
				now.Store(9007199254740999)
				return result, tc.err
			}}
			r := NewRunner(source, []JobHandler{handler}, RunnerConfig{ClockState: &fixtureClockState{clockstate.Synced}, ActivityFn: func(string, string) {}})
			r.wallNow = func() time.Time { return time.Unix(0, now.Load()) }
			writer := &clockCaptureWriter{job: job}
			r.WithStreamWriterFactory(func(*Job) StreamWriter { return writer })
			proceed, stream, start := r.claimJob(context.Background(), job)
			if proceed {
				r.executeJob(context.Background(), job, stream, start, false, 0)
			}
			if len(source.AckedJobs()) != tc.ack || len(source.NackedJobs()) != tc.nack || len(source.FailedJobs()) != tc.fail {
				t.Fatal("ACK/Nack/Fail changed")
			}
			if tc.kind == "" {
				if len(writer.carriers) != 0 {
					t.Fatal("invented terminal", writer.kinds)
				}
			} else {
				if !reflect.DeepEqual(writer.kinds, []string{tc.kind}) {
					t.Fatal("terminal count/kind", writer.kinds)
				}
				data := writer.carriers[0]
				if data["t_claim_wall_ns"] != "9007199254740993" || data["clock_state"] != clockstate.Synced {
					t.Fatal("missing observation", data)
				}
				if _, ok := data["t_done_wall_ns"].(string); !ok {
					t.Fatal("missing exact done")
				}
				if tc.name == "nilSuccess" {
					if output, _ := data["result"].(map[string]any); output != nil {
						t.Fatal("nil output changed")
					}
				}
			}
			if result != nil && proceed {
				if result.TClaimWallNs == nil || *result.TClaimWallNs != 9007199254740993 {
					t.Fatal("JobResult fields never populated")
				}
			}
		})
	}
}

func TestRunnerClockClaimBeforeRealLaneWaitAndImmutablePublicationRetry(t *testing.T) {
	withFastStreamWriteRetry(t)
	job := &Job{ID: "queued", Type: "CLOCK_FIXTURE", Payload: map[string]any{}}
	source := NewMockJobSource("fixture", nil)
	var now atomic.Int64
	now.Store(100)
	handler := clockFixtureHandler{func(context.Context, *Job, StreamWriter) (*JobResult, error) {
		now.Store(300)
		return &JobResult{Status: JobStatusSuccess}, nil
	}}
	r := NewRunner(source, []JobHandler{handler}, RunnerConfig{ClockState: &fixtureClockState{clockstate.Synced}, ActivityFn: func(string, string) {}})
	r.wallNow = func() time.Time { return time.Unix(0, now.Load()) }
	w := &clockCaptureWriter{job: job, MockStreamWriter: MockStreamWriter{WriteEndFailures: 2}}
	r.WithStreamWriterFactory(func(*Job) StreamWriter { return w })
	proceed, stream, start := r.claimJob(context.Background(), job)
	if !proceed {
		t.Fatal("claim refused")
	}
	l := newLane("clock-fixture", 1, 1, false)
	l.exec <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan struct{})
	ticket := l.reserveExecTicket()
	go func() { defer close(done); r.runLaneJob(ctx, l, job, stream, start, ticket) }()
	now.Store(200) // queued delivery's claim must not move to admission/execution.
	<-l.exec
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("fake lane did not finish")
	}
	if len(w.carriers) != 3 {
		t.Fatal("existing retry count changed", len(w.carriers))
	}
	for _, data := range w.carriers {
		if data["t_claim_wall_ns"] != "100" || data["t_done_wall_ns"] != "300" || !reflect.DeepEqual(data, w.carriers[0]) {
			t.Fatal("lane/retry recaptured clock", data)
		}
	}
	if len(source.AckedJobs()) != 1 {
		t.Fatal("success ACK changed")
	}
	old := job.clock
	now.Store(400)
	r.claimJob(context.Background(), job)
	if job.clock == old || job.clock.claim != 400 || job.clock.done != nil {
		t.Fatal("redelivery inherited observation")
	}
}

func TestRunnerClockHandlerOwnedEarlyTerminalStaysFirst(t *testing.T) {
	job := &Job{ID: "early", Type: "CLOCK_FIXTURE", Payload: map[string]any{}}
	var now atomic.Int64
	now.Store(100)
	p := &fixtureClockState{clockstate.Synced}
	h := clockFixtureHandler{func(_ context.Context, _ *Job, w StreamWriter) (*JobResult, error) {
		now.Store(200)
		if err := w.WriteEnd(map[string]any{"signed": "opaque"}); err != nil {
			return nil, err
		}
		p.state = clockstate.Unsynced
		now.Store(300)
		return &JobResult{Status: JobStatusCancelled}, nil
	}}
	s := NewMockJobSource("fixture", nil)
	r := NewRunner(s, []JobHandler{h}, RunnerConfig{ClockState: p, ActivityFn: func(string, string) {}})
	r.wallNow = func() time.Time { return time.Unix(0, now.Load()) }
	w := &clockCaptureWriter{job: job}
	r.WithStreamWriterFactory(func(*Job) StreamWriter { return w })
	_, stream, start := r.claimJob(context.Background(), job)
	r.executeJob(context.Background(), job, stream, start, false, 0)
	if len(w.carriers) != 1 || w.carriers[0]["t_done_wall_ns"] != "200" || w.carriers[0]["clock_state"] != clockstate.Synced {
		t.Fatal("early terminal was restamped", w.carriers)
	}
}

func NewMockJobSource(name string, jobs []*Job) *MockJobSource {
	return &MockJobSource{
		name:   name,
		jobs:   jobs,
		acked:  make([]*Job, 0),
		nacked: make([]*Job, 0),
	}
}

func (m *MockJobSource) Name() string {
	return m.name
}

func (m *MockJobSource) Connect(ctx context.Context) error {
	m.connected = true
	return nil
}

func (m *MockJobSource) Next(ctx context.Context) (*Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
		if m.jobIndex >= len(m.jobs) {
			return nil, nil
		}
		job := m.jobs[m.jobIndex]
		m.jobIndex++
		return job, nil
	}
}

func (m *MockJobSource) Ack(ctx context.Context, job *Job) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.acked = append(m.acked, job)
	return nil
}

func (m *MockJobSource) Nack(ctx context.Context, job *Job, err error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nacked = append(m.nacked, job)
	if m.requeueOnNack && willRetry(job) {
		redelivered := *job
		redelivered.Metadata.Attempts++
		m.jobs = append(m.jobs, &redelivered)
	}
	return nil
}

func (m *MockJobSource) Fail(ctx context.Context, job *Job, err error, data map[string]any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failed = append(m.failed, job)
	m.failedData = append(m.failedData, data)
	return nil
}

func (m *MockJobSource) IsJobCancelled(ctx context.Context, jobID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cancelledJobs == nil {
		return false
	}
	return m.cancelledJobs[jobID]
}

// SetCancelled flips a job's cancellation flag (thread-safe), so a test can
// trigger a mid-job cooperative cancel after execution has begun.
func (m *MockJobSource) SetCancelled(jobID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cancelledJobs == nil {
		m.cancelledJobs = make(map[string]bool)
	}
	m.cancelledJobs[jobID] = true
}

func (m *MockJobSource) Close() error {
	m.closed = true
	return nil
}

func (m *MockJobSource) AckedJobs() []*Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.acked
}

func (m *MockJobSource) NackedJobs() []*Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.nacked
}

func (m *MockJobSource) FailedJobs() []*Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.failed
}

func (m *MockJobSource) FailedData() []map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.failedData
}

// MockJobHandler is a test implementation of JobHandler.
type MockJobHandler struct {
	jobType    string
	shouldFail bool
	executed   []*Job
	mu         sync.Mutex
}

type contextBlockingHandler struct {
	started chan struct{}
}

func (h *contextBlockingHandler) CanHandle(jobType string) bool {
	return jobType == JobTypeHuddleJoin
}

func (h *contextBlockingHandler) Execute(ctx context.Context, _ *Job, _ StreamWriter) (*JobResult, error) {
	close(h.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

type teardownDebtOnCancellationHandler struct {
	started chan struct{}
}

func (h *teardownDebtOnCancellationHandler) CanHandle(jobType string) bool {
	return jobType == JobTypeHuddleJoin
}

func (h *teardownDebtOnCancellationHandler) Execute(ctx context.Context, _ *Job, _ StreamWriter) (*JobResult, error) {
	close(h.started)
	<-ctx.Done()
	return nil, errors.Join(ctx.Err(), jobhandlers.ErrHuddleTeardownPending)
}

func NewMockJobHandler(jobType string, shouldFail bool) *MockJobHandler {
	return &MockJobHandler{
		jobType:    jobType,
		shouldFail: shouldFail,
		executed:   make([]*Job, 0),
	}
}

func (m *MockJobHandler) CanHandle(jobType string) bool {
	return m.jobType == jobType
}

func (m *MockJobHandler) Execute(ctx context.Context, job *Job, stream StreamWriter) (*JobResult, error) {
	m.mu.Lock()
	m.executed = append(m.executed, job)
	m.mu.Unlock()

	if m.shouldFail {
		return &JobResult{
			Status: JobStatusFailure,
			Error:  errors.New("mock handler failure"),
		}, errors.New("mock handler failure")
	}

	return &JobResult{
		Status: JobStatusSuccess,
		Output: map[string]any{"executed": true},
	}, nil
}

func (m *MockJobHandler) ExecutedJobs() []*Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.executed
}

func TestRunnerHuddleCancellationInterruptsAndTerminatesWithoutRetry(t *testing.T) {
	job := &Job{ID: "huddle-job", Type: JobTypeHuddleJoin, Payload: map[string]any{}}
	source := NewMockJobSource("test", nil)
	source.cancelledJobs = map[string]bool{}
	handler := &contextBlockingHandler{started: make(chan struct{})}
	runner := NewRunner(source, []JobHandler{handler}, RunnerConfig{ActivityFn: func(string, string) {}})
	runner.huddleCancelPoll = time.Millisecond
	stream := &recordingStreamWriter{}
	done := make(chan bool, 1)
	go func() {
		done <- runner.executeJob(context.Background(), job, stream, time.Now(), false, 0)
	}()
	<-handler.started
	source.mu.Lock()
	source.cancelledJobs[job.ID] = true
	source.mu.Unlock()

	select {
	case ok := <-done:
		if ok {
			t.Fatal("cancelled huddle job reported success")
		}
	case <-time.After(time.Second):
		t.Fatal("huddle cancellation did not interrupt the handler")
	}
	if !stream.cancelled || stream.errored || stream.ended {
		t.Fatalf("terminal events cancelled=%v errored=%v ended=%v", stream.cancelled, stream.errored, stream.ended)
	}
	if len(source.AckedJobs()) != 1 || len(source.NackedJobs()) != 0 || len(source.FailedJobs()) != 0 {
		t.Fatalf("ack/nack/fail = %d/%d/%d", len(source.AckedJobs()), len(source.NackedJobs()), len(source.FailedJobs()))
	}
}

func TestRunnerHuddleCancellationRetainsTeardownDebtWithoutAck(t *testing.T) {
	job := &Job{ID: "huddle-job", Type: JobTypeHuddleJoin, Payload: map[string]any{}}
	source := NewMockJobSource("test", nil)
	source.cancelledJobs = map[string]bool{}
	handler := &teardownDebtOnCancellationHandler{started: make(chan struct{})}
	runner := NewRunner(source, []JobHandler{handler}, RunnerConfig{ActivityFn: func(string, string) {}})
	runner.huddleCancelPoll = time.Millisecond
	stream := &recordingStreamWriter{}
	done := make(chan bool, 1)
	go func() {
		done <- runner.executeJob(context.Background(), job, stream, time.Now(), false, 0)
	}()
	<-handler.started
	source.mu.Lock()
	source.cancelledJobs[job.ID] = true
	source.mu.Unlock()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("huddle cancellation did not interrupt the handler")
	}
	if stream.cancelled || stream.errored || stream.ended {
		t.Fatalf("terminal events cancelled=%v errored=%v ended=%v, want none", stream.cancelled, stream.errored, stream.ended)
	}
	if len(source.AckedJobs()) != 0 || len(source.NackedJobs()) != 1 || len(source.FailedJobs()) != 0 {
		t.Fatalf("ack/nack/fail = %d/%d/%d, want 0/1/0", len(source.AckedJobs()), len(source.NackedJobs()), len(source.FailedJobs()))
	}
}

func TestRunnerHuddleFailureIsTerminalForExactAttempt(t *testing.T) {
	job := &Job{ID: "huddle-job", Type: JobTypeHuddleJoin, Payload: map[string]any{}}
	source := NewMockJobSource("test", nil)
	handler := NewMockJobHandler(JobTypeHuddleJoin, true)
	runner := NewRunner(source, []JobHandler{handler}, RunnerConfig{ActivityFn: func(string, string) {}})
	runner.huddleCancelPoll = time.Millisecond
	stream := &recordingStreamWriter{}

	if runner.executeJob(context.Background(), job, stream, time.Now(), false, 0) {
		t.Fatal("failed huddle job reported success")
	}
	if len(source.FailedJobs()) != 1 || len(source.NackedJobs()) != 0 {
		t.Fatalf("failed/nacked = %d/%d", len(source.FailedJobs()), len(source.NackedJobs()))
	}
	if !stream.errored || stream.cancelled || stream.ended {
		t.Fatalf("terminal events errored=%v cancelled=%v ended=%v", stream.errored, stream.cancelled, stream.ended)
	}
}

type huddleTeardownThenSuccessHandler struct {
	executions int
}

func (h *huddleTeardownThenSuccessHandler) CanHandle(jobType string) bool {
	return jobType == JobTypeHuddleJoin
}

func (h *huddleTeardownThenSuccessHandler) Execute(context.Context, *Job, StreamWriter) (*JobResult, error) {
	h.executions++
	if h.executions == 1 {
		err := fmt.Errorf("%w: meetingd DELETE returned 500", jobhandlers.ErrHuddleTeardownPending)
		return &JobResult{Status: JobStatusFailure, Error: err}, err
	}
	return &JobResult{Status: JobStatusSuccess, Output: map[string]any{"cleaned": true}}, nil
}

func TestRunnerHuddleTeardownDebtNacksWithoutTerminalThenRedelivers(t *testing.T) {
	job := &Job{
		ID:       "huddle-job",
		Type:     JobTypeHuddleJoin,
		Payload:  map[string]any{},
		Metadata: JobMetadata{Attempts: 1, MaxAttempts: 3},
	}
	source := NewMockJobSource("test", []*Job{job})
	source.requeueOnNack = true
	handler := &huddleTeardownThenSuccessHandler{}
	runner := NewRunner(source, []JobHandler{handler}, RunnerConfig{ActivityFn: func(string, string) {}})
	stream := &MockStreamWriter{}
	runner.WithStreamWriterFactory(func(*Job) StreamWriter { return stream })

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	if handler.executions != 2 {
		t.Fatalf("handler executions = %d, want teardown retry + success", handler.executions)
	}
	if len(source.NackedJobs()) != 1 || len(source.AckedJobs()) != 1 || len(source.FailedJobs()) != 0 {
		t.Fatalf("nack/ack/fail = %d/%d/%d, want 1/1/0", len(source.NackedJobs()), len(source.AckedJobs()), len(source.FailedJobs()))
	}
	if stream.errorCount != 0 || stream.endCount != 0 {
		t.Fatalf("terminal error/end = %d/%d, want 0/0 (coordinator-owned)", stream.errorCount, stream.endCount)
	}
}

func TestRunnerSuccessfulHuddleJoinRawAcksWithoutLocalTerminal(t *testing.T) {
	job := &Job{ID: "huddle-job", Type: JobTypeHuddleJoin, Payload: map[string]any{}}
	source := NewMockJobSource("test", nil)
	handler := NewMockJobHandler(JobTypeHuddleJoin, false)
	runner := NewRunner(source, []JobHandler{handler}, RunnerConfig{ActivityFn: func(string, string) {}})
	stream := &MockStreamWriter{}

	if !runner.executeJob(context.Background(), job, stream, time.Now(), false, 0) {
		t.Fatal("successful huddle job reported failure")
	}
	if len(source.AckedJobs()) != 1 || len(source.NackedJobs()) != 0 || len(source.FailedJobs()) != 0 {
		t.Fatalf("ack/nack/fail = %d/%d/%d, want 1/0/0", len(source.AckedJobs()), len(source.NackedJobs()), len(source.FailedJobs()))
	}
	if stream.errorCount != 0 || stream.endCount != 0 {
		t.Fatalf("terminal error/end = %d/%d, want 0/0 (coordinator-owned)", stream.errorCount, stream.endCount)
	}
}

// MockStreamWriter is a test implementation of StreamWriter.
//
// WriteEndErr / WriteErrorErr let a test simulate a failed publish (network
// blip, WS hiccup, transient API error) -- the exact scenario citadel-cli#559
// left unobservable when WriteEnd/WriteError's return value was discarded in
// Runner.processJob. The write is still recorded (ended/errored flip to true,
// as a real StreamWriter would have attempted the publish); only the RETURN
// VALUE is the injected error, so tests can assert both "the publish was
// attempted" and "the runner logged/handled the failure to publish."
type MockStreamWriter struct {
	claimed        bool
	claimedVersion string
	started        bool
	chunks         []string
	ended          bool
	errored        bool
	erroredErr     error
	erroredRecover bool
	cancelled      bool

	// progress captures every WriteProgress event (aceteam#10876 C1), so a test
	// can assert throttled progress was published and inspect the latest snapshot.
	progress []map[string]any

	// endCount/errorCount count every WriteEnd/WriteError call, not just
	// whether one happened -- needed to assert "exactly one terminal event"
	// (issue #826) when the SAME writer instance is reused across multiple
	// processJob dispatches for one job id (a retry-then-succeed sequence).
	endCount   int
	errorCount int

	// endResult captures the most recent WriteEnd payload so a test can assert
	// on the terminal success output (e.g. the model_warming backpressure signal
	// and latency metrics, citadel-cli#908).
	endResult map[string]any

	// WriteEndErr, when non-nil, is returned by WriteEnd instead of nil.
	WriteEndErr error
	// WriteErrorErr, when non-nil, is returned by WriteError instead of nil.
	WriteErrorErr error

	// claimedCalls/endCalls count every WriteClaimed/WriteEnd invocation
	// (including ones swallowed by the retry below), so a test can pin exactly
	// how many attempts retryStreamWrite made (citadel-cli#985) -- endCount
	// above already served that role for WriteEnd pre-retry; endCalls is kept
	// as a clearer, retry-aware name used by the new tests without disturbing
	// endCount's existing callers.
	claimedCalls int
	endCalls     int

	// WriteClaimedFailures / WriteEndFailures, when > 0, make the first N
	// calls to WriteClaimed / WriteEnd return WriteClaimedErr / WriteEndErr
	// (or a generic error if unset) before succeeding on call N+1 -- unlike
	// the "always fail" WriteEndErr-alone contract used by the pre-#985
	// tests, this simulates a TRANSIENT publish failure that
	// retryStreamWrite's bounded retry should recover from.
	WriteClaimedFailures int
	WriteClaimedErr      error
	WriteEndFailures     int
}

func (m *MockStreamWriter) WriteClaimed(agentVersion string) error {
	m.claimed = true
	m.claimedVersion = agentVersion
	m.claimedCalls++
	if m.claimedCalls <= m.WriteClaimedFailures {
		if m.WriteClaimedErr != nil {
			return m.WriteClaimedErr
		}
		return errors.New("simulated transient claimed-publish failure")
	}
	return nil
}

func (m *MockStreamWriter) WriteStart(message string) error {
	m.started = true
	return nil
}

func (m *MockStreamWriter) WriteChunk(content string, index int) error {
	m.chunks = append(m.chunks, content)
	return nil
}

func (m *MockStreamWriter) WriteEnd(result map[string]any) error {
	m.ended = true
	m.endCount++
	m.endCalls++
	m.endResult = result
	// WriteEndFailures==0 preserves the original "always fail while WriteEndErr
	// is set" contract the pre-#985 tests rely on. WriteEndFailures>0 is the
	// new transient-failure contract: fail exactly that many calls, then
	// succeed, so a test can pin retryStreamWrite's bounded retry recovering.
	if m.WriteEndFailures == 0 {
		return m.WriteEndErr
	}
	if m.endCalls <= m.WriteEndFailures {
		if m.WriteEndErr != nil {
			return m.WriteEndErr
		}
		return errors.New("simulated transient end-publish failure")
	}
	return nil
}

func (m *MockStreamWriter) WriteError(err error, recoverable bool) error {
	m.errored = true
	m.erroredErr = err
	m.erroredRecover = recoverable
	m.errorCount++
	return m.WriteErrorErr
}

func (m *MockStreamWriter) WriteCancelled(reason string) error {
	m.cancelled = true
	return nil
}

func (m *MockStreamWriter) WriteProgress(event map[string]any) error {
	m.progress = append(m.progress, event)
	return nil
}

func TestNewRunner(t *testing.T) {
	source := NewMockJobSource("test", nil)
	handlers := []JobHandler{NewMockJobHandler("TEST_JOB", false)}
	config := RunnerConfig{
		WorkerID: "test-worker",
		Verbose:  true,
	}

	runner := NewRunner(source, handlers, config)

	if runner == nil {
		t.Fatal("NewRunner returned nil")
	}
	if runner.source != source {
		t.Error("Runner source not set correctly")
	}
	if len(runner.handlers) != 1 {
		t.Errorf("Runner handlers count = %d, want 1", len(runner.handlers))
	}
	if runner.config.WorkerID != "test-worker" {
		t.Errorf("Runner config.WorkerID = %s, want test-worker", runner.config.WorkerID)
	}
}

func TestRunnerWithStreamWriterFactory(t *testing.T) {
	source := NewMockJobSource("test", nil)
	handlers := []JobHandler{}
	config := RunnerConfig{WorkerID: "test"}

	runner := NewRunner(source, handlers, config)

	factory := func(job *Job) StreamWriter {
		return &MockStreamWriter{}
	}

	result := runner.WithStreamWriterFactory(factory)

	if result != runner {
		t.Error("WithStreamWriterFactory should return the runner for chaining")
	}
	if runner.streamWriterFactory == nil {
		t.Error("streamWriterFactory should be set")
	}
}

func TestRunnerProcessesJobs(t *testing.T) {
	jobs := []*Job{
		{ID: "job-1", Type: "TEST_JOB", Payload: map[string]any{}},
		{ID: "job-2", Type: "TEST_JOB", Payload: map[string]any{}},
	}

	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler("TEST_JOB", false)
	handlers := []JobHandler{handler}
	config := RunnerConfig{WorkerID: "test-worker"}

	runner := NewRunner(source, handlers, config)

	// Run with timeout context
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	runner.Run(ctx)

	// Check that jobs were processed
	executed := handler.ExecutedJobs()
	if len(executed) != 2 {
		t.Errorf("Executed jobs = %d, want 2", len(executed))
	}

	// Check that jobs were acked
	acked := source.AckedJobs()
	if len(acked) != 2 {
		t.Errorf("Acked jobs = %d, want 2", len(acked))
	}

	// Check source was closed
	if !source.closed {
		t.Error("Source should be closed after Run")
	}
}

func TestRunnerNacksFailedJobs(t *testing.T) {
	jobs := []*Job{
		{ID: "job-1", Type: "FAIL_JOB", Payload: map[string]any{}},
	}

	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler("FAIL_JOB", true) // This handler fails
	handlers := []JobHandler{handler}
	config := RunnerConfig{WorkerID: "test-worker"}

	runner := NewRunner(source, handlers, config)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	runner.Run(ctx)

	// Check that job was executed
	executed := handler.ExecutedJobs()
	if len(executed) != 1 {
		t.Errorf("Executed jobs = %d, want 1", len(executed))
	}

	// Check that job was nacked (not acked)
	nacked := source.NackedJobs()
	if len(nacked) != 1 {
		t.Errorf("Nacked jobs = %d, want 1", len(nacked))
	}

	acked := source.AckedJobs()
	if len(acked) != 0 {
		t.Errorf("Acked jobs = %d, want 0", len(acked))
	}
}

func TestRunnerAgentUpdateDeterministicRefusalFailsWithoutNack(t *testing.T) {
	job := &Job{
		ID:          "agent-update-stale",
		Type:        JobTypeAgentUpdate,
		SourceQueue: perNodeQueue,
		Payload:     map[string]any{"target_version": "not-a-semver"},
	}
	source := NewMockJobSource("test", []*Job{job})
	handler := newTestHandler(t, nil)
	runner := NewRunner(source, []JobHandler{handler}, RunnerConfig{WorkerID: "test-worker"})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	runner.Run(ctx)
	if len(source.FailedJobs()) != 1 {
		t.Fatalf("Failed jobs = %d, want 1", len(source.FailedJobs()))
	}
	if len(source.NackedJobs()) != 0 {
		t.Fatalf("Nacked jobs = %d, want 0", len(source.NackedJobs()))
	}
	if len(source.AckedJobs()) != 0 {
		t.Fatalf("Acked jobs = %d, want 0", len(source.AckedJobs()))
	}
}

func TestRunnerAgentUpdateTransientFailuresNack(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload map[string]any
		mutate  func(*AgentUpdateConfig)
	}{
		{
			name:    "lock",
			payload: map[string]any{"target_version": "v2.47.0"},
			mutate: func(c *AgentUpdateConfig) {
				c.CheckExact = func(context.Context, string) (string, update.VersionRelation, error) {
					return "", 0, errors.New("update lock unavailable")
				}
			},
		},
		{
			name: "network",
			mutate: func(c *AgentUpdateConfig) {
				c.GetRelease = func(string) (*update.Release, error) {
					return nil, errors.New("temporary network failure")
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := agentUpdateJob(perNodeQueue, tc.payload)
			source := NewMockJobSource("test", []*Job{job})
			runner := NewRunner(source, []JobHandler{newTestHandler(t, tc.mutate)}, RunnerConfig{WorkerID: "test-worker"})
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			runner.Run(ctx)
			if len(source.NackedJobs()) != 1 || len(source.FailedJobs()) != 0 || len(source.AckedJobs()) != 0 {
				t.Fatalf("nack/fail/ack = %d/%d/%d, want 1/0/0", len(source.NackedJobs()), len(source.FailedJobs()), len(source.AckedJobs()))
			}
		})
	}
}

// TestRunnerUnsupportedJobTypeFailsTerminally verifies that a job whose type has
// no registered handler is terminally Failed (failed status + ACK) rather than
// Nacked. A Nack would leave the message pending in the consumer group and it
// would be redelivered by orphan recovery, re-failing forever, while the backend
// only ever saw an opaque dispatch timeout (issue #382).
func TestRunnerUnsupportedJobTypeFailsTerminally(t *testing.T) {
	jobs := []*Job{
		{ID: "job-1", Type: "UNKNOWN_JOB", Payload: map[string]any{}},
	}

	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler("OTHER_JOB", false) // Doesn't handle UNKNOWN_JOB
	handlers := []JobHandler{handler}
	config := RunnerConfig{WorkerID: "test-worker", AgentVersion: "v2.46.0"}

	runner := NewRunner(source, handlers, config)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	runner.Run(ctx)

	// The unsupported job must be terminally Failed (removed from the PEL),
	// NOT Nacked (which would leave it pending and retried forever).
	failed := source.FailedJobs()
	if len(failed) != 1 {
		t.Fatalf("Failed jobs = %d, want 1", len(failed))
	}
	if len(source.NackedJobs()) != 0 {
		t.Errorf("Nacked jobs = %d, want 0 (should Fail, not Nack)", len(source.NackedJobs()))
	}
	if len(source.AckedJobs()) != 0 {
		t.Errorf("Acked jobs = %d, want 0 (Fail carries its own ack, not a plain Ack)", len(source.AckedJobs()))
	}

	// The structured failure must carry the marker, the offending job type, and
	// the node's agent version -- this is what the backend surfaces as an
	// actionable "node vX.Y.Z doesn't support TYPE" message.
	data := source.FailedData()
	if len(data) != 1 {
		t.Fatalf("FailedData entries = %d, want 1", len(data))
	}
	d := data[0]
	if d["unsupported_job_type"] != true {
		t.Errorf("unsupported_job_type = %v, want true", d["unsupported_job_type"])
	}
	if d["job_type"] != "UNKNOWN_JOB" {
		t.Errorf("job_type = %v, want UNKNOWN_JOB", d["job_type"])
	}
	if d["agent_version"] != "v2.46.0" {
		t.Errorf("agent_version = %v, want v2.46.0", d["agent_version"])
	}

	// Handler should not have executed anything.
	if len(handler.ExecutedJobs()) != 0 {
		t.Errorf("Executed jobs = %d, want 0", len(handler.ExecutedJobs()))
	}
}

// TestRunnerUnsupportedJobTypeDistinguishesGatedFromUnknown pins aceteam#9962's
// fix: a job type this build knows about but did not register this run because
// of a runtime gate (e.g. FILE_READ with the node's files permission off) gets
// a message naming the actual gate, never the generic "(update the node)" text
// -- which is reserved for a type genuinely absent from allKnownJobTypes.
func TestRunnerUnsupportedJobTypeDistinguishesGatedFromUnknown(t *testing.T) {
	jobs := []*Job{
		// FILE_READ: known to the build (in allKnownJobTypes) and present in
		// gatedJobTypeReasons, but no FILE_READ handler is registered below --
		// exactly the "files permission disabled" shape from the issue.
		{ID: "job-gated", Type: JobTypeFileRead, Payload: map[string]any{}},
		// HUDDLE_JOIN is known to the build but is not registered when the
		// node's default-on meeting capability has been explicitly disabled.
		{ID: "job-huddle-gated", Type: JobTypeHuddleJoin, Payload: map[string]any{}},
		// A type this build has never heard of at all.
		{ID: "job-unknown", Type: "TOTALLY_MADE_UP_JOB_TYPE", Payload: map[string]any{}},
	}

	source := NewMockJobSource("test", jobs)
	handlers := []JobHandler{NewMockJobHandler(JobTypeShellCommand, false)}
	config := RunnerConfig{WorkerID: "test-worker", AgentVersion: "v2.165.0"}

	runner := NewRunner(source, handlers, config)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	failed := source.FailedJobs()
	data := source.FailedData()
	if len(failed) != 3 || len(data) != 3 {
		t.Fatalf("Failed jobs = %d, data = %d, want 3 each", len(failed), len(data))
	}

	byType := make(map[string]map[string]any)
	for i, job := range failed {
		byType[job.Type] = data[i]
	}

	gated := byType[JobTypeFileRead]
	if gated == nil {
		t.Fatalf("no failure recorded for %s", JobTypeFileRead)
	}
	if gated["known_to_build"] != true {
		t.Errorf("FILE_READ known_to_build = %v, want true", gated["known_to_build"])
	}
	reason, _ := gated["unregistered_reason"].(string)
	if reason == "" || !strings.Contains(reason, "files") {
		t.Errorf("FILE_READ unregistered_reason = %q, want it to name the files permission", reason)
	}

	huddleGated := byType[JobTypeHuddleJoin]
	if huddleGated == nil {
		t.Fatalf("no failure recorded for %s", JobTypeHuddleJoin)
	}
	if huddleGated["known_to_build"] != true {
		t.Errorf("HUDDLE_JOIN known_to_build = %v, want true", huddleGated["known_to_build"])
	}
	huddleReason, _ := huddleGated["unregistered_reason"].(string)
	if !strings.Contains(huddleReason, "meeting capability") {
		t.Errorf("HUDDLE_JOIN unregistered_reason = %q, want it to name the meeting capability", huddleReason)
	}

	unknown := byType["TOTALLY_MADE_UP_JOB_TYPE"]
	if unknown == nil {
		t.Fatalf("no failure recorded for TOTALLY_MADE_UP_JOB_TYPE")
	}
	if _, present := unknown["known_to_build"]; present {
		t.Errorf("unknown type must not carry known_to_build, got %v", unknown["known_to_build"])
	}
	if _, present := unknown["unregistered_reason"]; present {
		t.Errorf("unknown type must not carry unregistered_reason, got %v", unknown["unregistered_reason"])
	}
}

// TestGatedJobTypeReasonsAreAllKnownToBuild ensures every job type named in
// gatedJobTypeReasons is one this build genuinely knows about (it appears in
// allKnownJobTypes) -- a gate reason for a type outside that list could never
// be reached by failUnsupportedJobType's branch, silently rotting the message.
func TestGatedJobTypeReasonsAreAllKnownToBuild(t *testing.T) {
	known := make(map[string]bool, len(allKnownJobTypes))
	for _, jt := range allKnownJobTypes {
		known[jt] = true
	}
	for jt := range gatedJobTypeReasons {
		if !known[jt] {
			t.Errorf("gatedJobTypeReasons contains %q, which is not in allKnownJobTypes", jt)
		}
	}
}

// TestRunnerFileWriteBytesUnsupportedReasonNamesWorkspaceNotPermission pins
// citadel-cli#1150: after #1112, FILE_WRITE_BYTES registers whenever a
// workspace is configured and refuses structurally at execute time when Files
// is disabled, so the ONLY case that reaches failUnsupportedJobType is a node
// with NO workspace. Its gate reason must name the workspace and must NOT
// point at the files permission (a permission toggle cannot help a
// no-workspace node -- registration needs WorkspaceDir != "" regardless).
func TestRunnerFileWriteBytesUnsupportedReasonNamesWorkspaceNotPermission(t *testing.T) {
	// FILE_WRITE_BYTES is known to the build and in gatedJobTypeReasons, but no
	// handler is registered below -- the no-workspace shape from the issue.
	jobs := []*Job{
		{ID: "job-write-bytes", Type: JobTypeFileWriteBytes, Payload: map[string]any{}},
	}

	source := NewMockJobSource("test", jobs)
	handlers := []JobHandler{NewMockJobHandler(JobTypeShellCommand, false)}
	config := RunnerConfig{WorkerID: "test-worker", AgentVersion: "v2.171.0"}

	runner := NewRunner(source, handlers, config)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	failed := source.FailedJobs()
	data := source.FailedData()
	if len(failed) != 1 || len(data) != 1 {
		t.Fatalf("Failed jobs = %d, data = %d, want 1 each", len(failed), len(data))
	}
	if failed[0].Type != JobTypeFileWriteBytes {
		t.Fatalf("failed job type = %q, want %q", failed[0].Type, JobTypeFileWriteBytes)
	}
	if data[0]["known_to_build"] != true {
		t.Errorf("FILE_WRITE_BYTES known_to_build = %v, want true", data[0]["known_to_build"])
	}
	reason, _ := data[0]["unregistered_reason"].(string)
	if !strings.Contains(reason, "workspace") {
		t.Errorf("FILE_WRITE_BYTES unregistered_reason = %q, want it to name the workspace", reason)
	}
	if strings.Contains(reason, "files") || strings.Contains(reason, "citadel_set_worker_permission") {
		t.Errorf("FILE_WRITE_BYTES unregistered_reason = %q, must NOT point at the files permission", reason)
	}
}

// TestRunnerUnsupportedJobTypePublishesTerminalError verifies that the
// unsupported-type path publishes a non-recoverable terminal error event
// through the stream writer. The streaming dispatch path waits on this event;
// without it the backend times out after ~30s (issue #382).
func TestRunnerUnsupportedJobTypePublishesTerminalError(t *testing.T) {
	jobs := []*Job{
		{ID: "job-1", Type: "COBROWSE", Payload: map[string]any{}},
	}

	source := NewMockJobSource("test", jobs)
	handlers := []JobHandler{NewMockJobHandler("SHELL_COMMAND", false)}
	config := RunnerConfig{WorkerID: "test-worker", AgentVersion: "v2.46.0"}

	runner := NewRunner(source, handlers, config)

	stream := &MockStreamWriter{}
	runner.WithStreamWriterFactory(func(job *Job) StreamWriter { return stream })

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	runner.Run(ctx)

	if !stream.errored {
		t.Fatal("expected a terminal error event to be published for the unsupported type")
	}
	if stream.erroredRecover {
		t.Error("unsupported-type error should be non-recoverable")
	}
	if stream.erroredErr == nil {
		t.Fatal("expected a non-nil error on the published terminal event")
	}
	msg := stream.erroredErr.Error()
	var refusal *jobhandlers.ShellRefusal
	if !errors.As(stream.erroredErr, &refusal) || refusal.Reason != "handler_unavailable" || strings.Contains(msg, "update the node") {
		t.Errorf("known COBROWSE without a handler must be a typed unavailable refusal: %q", msg)
	}
	if stream.ended {
		t.Error("WriteEnd should not be called for an unsupported job type")
	}
}

// TestRunnerKnownJobTypeStillDispatches guards against a regression: a job whose
// type IS registered must still dispatch to its handler and be Acked, never
// routed through the unsupported-type Fail path.
func TestRunnerKnownJobTypeStillDispatches(t *testing.T) {
	jobs := []*Job{
		{ID: "job-1", Type: "SHELL_COMMAND", Payload: map[string]any{}},
	}

	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler("SHELL_COMMAND", false)
	handlers := []JobHandler{handler}
	config := RunnerConfig{WorkerID: "test-worker", AgentVersion: "v2.46.0"}

	runner := NewRunner(source, handlers, config)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	runner.Run(ctx)

	if len(handler.ExecutedJobs()) != 1 {
		t.Errorf("Executed jobs = %d, want 1", len(handler.ExecutedJobs()))
	}
	if len(source.AckedJobs()) != 1 {
		t.Errorf("Acked jobs = %d, want 1", len(source.AckedJobs()))
	}
	if len(source.FailedJobs()) != 0 {
		t.Errorf("Failed jobs = %d, want 0 for a known type", len(source.FailedJobs()))
	}
}

// TestRunnerPublishesClaimedBeforeExecution verifies the claim-ack contract
// (aceteam#6000): when a job is read off the queue the runner publishes a
// "claimed" event carrying the node's agent version BEFORE any handler work, so
// the backend dispatcher can distinguish a live worker from a wedged/dead one
// within a short window.
func TestRunnerPublishesClaimedBeforeExecution(t *testing.T) {
	jobs := []*Job{
		{ID: "job-1", Type: "SHELL_COMMAND", Payload: map[string]any{}},
	}

	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler("SHELL_COMMAND", false)
	config := RunnerConfig{WorkerID: "test-worker", AgentVersion: "v2.81.0"}

	runner := NewRunner(source, []JobHandler{handler}, config)

	stream := &MockStreamWriter{}
	runner.WithStreamWriterFactory(func(job *Job) StreamWriter { return stream })

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	runner.Run(ctx)

	if !stream.claimed {
		t.Fatal("expected a claimed event to be published when the job was read")
	}
	if stream.claimedVersion != "v2.81.0" {
		t.Errorf("claimed agent_version = %q, want v2.81.0", stream.claimedVersion)
	}
	if !stream.started {
		t.Error("expected the job to also proceed to WriteStart after claiming")
	}
}

// withFastStreamWriteRetry shrinks retryStreamWrite's attempt count/backoff to
// values a unit test can afford to actually wait out, restoring the real
// values afterward. The production defaults (a couple of quick attempts, up
// to a few hundred ms of backoff) are chosen for real network transients, not
// for a test binary -- see the streamWriteRetryAttempts/streamWriteRetryBackoff
// doc comment in runner.go for why they must stay small in production too.
func withFastStreamWriteRetry(t *testing.T) {
	t.Helper()
	origAttempts := streamWriteRetryAttempts
	origBackoff := streamWriteRetryBackoff
	streamWriteRetryAttempts = 3
	streamWriteRetryBackoff = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() {
		streamWriteRetryAttempts = origAttempts
		streamWriteRetryBackoff = origBackoff
	})
}

// TestRetryStreamWriteClampsBackoffIndexWhenAttemptsExceedBackoffLength pins
// a PR #986 review fix: streamWriteRetryAttempts and streamWriteRetryBackoff
// are independent package vars (retuned separately -- that is the whole
// point of making them vars), so indexing streamWriteRetryBackoff[attempt]
// before checking it's in range panics the moment attempts exceeds the
// backoff slice's length. It only "worked" before because the production
// defaults (3 attempts, 2 backoff entries) sit exactly at the boundary.
// Setting attempts strictly greater than len(backoff)+1 reproduces the crash
// against the pre-fix code (panic: index out of range) and asserts the fixed
// version neither panics nor loses the retry -- it still calls write the
// full attempt budget and recovers when a later attempt succeeds.
func TestRetryStreamWriteClampsBackoffIndexWhenAttemptsExceedBackoffLength(t *testing.T) {
	origAttempts := streamWriteRetryAttempts
	origBackoff := streamWriteRetryBackoff
	t.Cleanup(func() {
		streamWriteRetryAttempts = origAttempts
		streamWriteRetryBackoff = origBackoff
	})

	// 2 backoff entries but 5 attempts: attempt indices 2 and 3 (0-based, the
	// waits between attempts 3->4 and 4->5) have no corresponding backoff
	// entry and must clamp to the last one instead of indexing out of range.
	streamWriteRetryBackoff = []time.Duration{time.Millisecond, time.Millisecond}
	streamWriteRetryAttempts = 5

	calls := 0
	err := retryStreamWrite(context.Background(), func() error {
		calls++
		if calls < 5 {
			return errors.New("transient")
		}
		return nil
	})

	if err != nil {
		t.Fatalf("retryStreamWrite returned error = %v, want nil (success on the final attempt)", err)
	}
	if calls != 5 {
		t.Fatalf("write called %d times, want 5 (retry must still run the full budget when attempts > len(backoff))", calls)
	}
}

// TestRunnerRetriesWriteClaimedOnTransientFailureThenSucceeds pins the
// citadel-cli#985 fix: a WriteClaimed failure used to be permanent (one
// attempt, log a warning, move on), so a single transient publish failure
// silently lost the claim-ack the coordinator's fast-fail window depends on.
// retryStreamWrite must give it a couple of extra chances and, when a later
// attempt succeeds, the job must proceed exactly as if the first attempt had
// succeeded -- no warning, execution and Ack unaffected.
func TestRunnerRetriesWriteClaimedOnTransientFailureThenSucceeds(t *testing.T) {
	withFastStreamWriteRetry(t)

	jobs := []*Job{
		{ID: "job-1", Type: "SHELL_COMMAND", Payload: map[string]any{}},
	}
	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler("SHELL_COMMAND", false)

	var activityMu sync.Mutex
	var activityMessages []string
	config := RunnerConfig{
		WorkerID:     "test-worker",
		AgentVersion: "v2.144.0",
		ActivityFn: func(level, msg string) {
			activityMu.Lock()
			activityMessages = append(activityMessages, level+": "+msg)
			activityMu.Unlock()
		},
	}
	runner := NewRunner(source, []JobHandler{handler}, config)

	// Fails the first 2 calls, succeeds on the 3rd -- within the 3-attempt
	// budget withFastStreamWriteRetry configures.
	stream := &MockStreamWriter{WriteClaimedFailures: 2}
	runner.WithStreamWriterFactory(func(job *Job) StreamWriter { return stream })

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	if stream.claimedCalls != 3 {
		t.Fatalf("WriteClaimed calls = %d, want 3 (2 injected failures + 1 success)", stream.claimedCalls)
	}
	if !stream.claimed {
		t.Fatal("expected the claimed event to have been attempted")
	}
	if stream.claimedVersion != "v2.144.0" {
		t.Errorf("claimed agent_version = %q, want v2.144.0", stream.claimedVersion)
	}
	if !stream.started {
		t.Error("expected the job to proceed to WriteStart once the claimed retry succeeded")
	}

	activityMu.Lock()
	messages := append([]string(nil), activityMessages...)
	activityMu.Unlock()
	for _, m := range messages {
		if strings.Contains(m, "Failed to publish claimed event") {
			t.Errorf("did not expect a claimed-publish warning once the retry succeeded, got: %v", messages)
		}
	}

	if len(source.AckedJobs()) != 1 {
		t.Errorf("Acked jobs = %d, want 1", len(source.AckedJobs()))
	}
}

// TestRunnerWriteClaimedStillWarnsAfterExhaustingRetries pins the boundary of
// the #985 fix: retryStreamWrite gives WriteClaimed extra chances, but it is
// still bounded and still non-fatal once exhausted -- the job proceeds and the
// existing warning-log contract is unchanged, just reached after more than one
// attempt.
func TestRunnerWriteClaimedStillWarnsAfterExhaustingRetries(t *testing.T) {
	withFastStreamWriteRetry(t)

	jobs := []*Job{
		{ID: "job-1", Type: "SHELL_COMMAND", Payload: map[string]any{}},
	}
	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler("SHELL_COMMAND", false)

	var activityMu sync.Mutex
	var activityMessages []string
	config := RunnerConfig{
		WorkerID:     "test-worker",
		AgentVersion: "v2.144.0",
		ActivityFn: func(level, msg string) {
			activityMu.Lock()
			activityMessages = append(activityMessages, level+": "+msg)
			activityMu.Unlock()
		},
	}
	runner := NewRunner(source, []JobHandler{handler}, config)

	// Fails every call -- outlives the 3-attempt retry budget entirely.
	stream := &MockStreamWriter{WriteClaimedFailures: 999}
	runner.WithStreamWriterFactory(func(job *Job) StreamWriter { return stream })

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	if stream.claimedCalls != 3 {
		t.Fatalf("WriteClaimed calls = %d, want exactly 3 (the retry budget), no more and no less", stream.claimedCalls)
	}

	activityMu.Lock()
	messages := append([]string(nil), activityMessages...)
	activityMu.Unlock()
	foundWarning := false
	for _, m := range messages {
		if strings.Contains(m, "warning") && strings.Contains(m, "Failed to publish claimed event") && strings.Contains(m, "job-1") {
			foundWarning = true
			break
		}
	}
	if !foundWarning {
		t.Errorf("expected a warning log once retries were exhausted, got messages: %v", messages)
	}

	// The job still proceeds -- retries exhausted is still the pre-#985
	// non-fatal outcome, just reached after more than one attempt.
	if !stream.started {
		t.Error("expected the job to still proceed to WriteStart after retries were exhausted")
	}
	if len(source.AckedJobs()) != 1 {
		t.Errorf("Acked jobs = %d, want 1", len(source.AckedJobs()))
	}
}

// TestRunnerRetriesWriteEndOnTransientFailureThenSucceeds is the WriteEnd
// analogue of TestRunnerRetriesWriteClaimedOnTransientFailureThenSucceeds.
// Losing WriteEnd is worse than losing WriteClaimed (the job succeeded but the
// result is never delivered), so it shares the same retryStreamWrite helper
// rather than a second implementation.
func TestRunnerRetriesWriteEndOnTransientFailureThenSucceeds(t *testing.T) {
	withFastStreamWriteRetry(t)

	jobs := []*Job{
		{ID: "job-1", Type: JobTypeServiceStart, Payload: map[string]any{"service": "vllm"}},
	}
	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler(JobTypeServiceStart, false) // succeeds

	var activityMu sync.Mutex
	var activityMessages []string
	config := RunnerConfig{
		WorkerID:     "test-worker",
		AgentVersion: "v2.144.0",
		ActivityFn: func(level, msg string) {
			activityMu.Lock()
			activityMessages = append(activityMessages, level+": "+msg)
			activityMu.Unlock()
		},
	}
	runner := NewRunner(source, []JobHandler{handler}, config)

	// Fails the first 2 calls, succeeds on the 3rd.
	stream := &MockStreamWriter{WriteEndFailures: 2}
	runner.WithStreamWriterFactory(func(job *Job) StreamWriter { return stream })

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	if stream.endCalls != 3 {
		t.Fatalf("WriteEnd calls = %d, want 3 (2 injected failures + 1 success)", stream.endCalls)
	}

	activityMu.Lock()
	messages := append([]string(nil), activityMessages...)
	activityMu.Unlock()
	for _, m := range messages {
		if strings.Contains(m, "Failed to publish terminal end event") {
			t.Errorf("did not expect a terminal-end warning once the retry succeeded, got: %v", messages)
		}
	}

	// finishSuccess's write-then-Ack ordering must be unaffected by the retry:
	// exactly one Ack, no Nack, once the retried WriteEnd finally succeeds.
	if len(source.AckedJobs()) != 1 {
		t.Errorf("Acked jobs = %d, want 1", len(source.AckedJobs()))
	}
	if len(source.NackedJobs()) != 0 {
		t.Errorf("Nacked jobs = %d, want 0", len(source.NackedJobs()))
	}
}

// TestRunnerDoesNotClaimForeignTargetedJob verifies that a shared-stream message
// addressed to a different node (target_node mismatch) is skipped WITHOUT
// publishing a claim. Only the owning node claims; otherwise the dispatcher
// would see a false claim from a node that never runs the job.
func TestRunnerDoesNotClaimForeignTargetedJob(t *testing.T) {
	jobs := []*Job{
		{ID: "job-1", Type: "SHELL_COMMAND", Payload: map[string]any{"target_node": "other-node"}},
	}

	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler("SHELL_COMMAND", false)
	config := RunnerConfig{WorkerID: "test-worker", NodeID: "this-node", AgentVersion: "v2.81.0"}

	runner := NewRunner(source, []JobHandler{handler}, config)

	stream := &MockStreamWriter{}
	runner.WithStreamWriterFactory(func(job *Job) StreamWriter { return stream })

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	runner.Run(ctx)

	if stream.claimed {
		t.Error("a job targeted at another node must not be claimed by this node")
	}
	if len(handler.ExecutedJobs()) != 0 {
		t.Errorf("Executed jobs = %d, want 0 for a foreign-targeted job", len(handler.ExecutedJobs()))
	}
}

// TestRunnerSupportedJobTypesReflectsRegistration verifies that the reported
// supported-types set only includes types the node actually has a handler for.
func TestRunnerSupportedJobTypesReflectsRegistration(t *testing.T) {
	source := NewMockJobSource("test", nil)
	handlers := []JobHandler{
		NewMockJobHandler(JobTypeShellCommand, false),
		NewMockJobHandler(JobTypeCobrowse, false),
	}
	runner := NewRunner(source, handlers, RunnerConfig{WorkerID: "test"})

	got := runner.SupportedJobTypes()
	want := map[string]bool{JobTypeCobrowse: true, JobTypeShellCommand: true}
	if len(got) != len(want) {
		t.Fatalf("supportedJobTypes() = %v, want %d entries", got, len(want))
	}
	for _, jt := range got {
		if !want[jt] {
			t.Errorf("supportedJobTypes() included unexpected type %q", jt)
		}
	}
	// Result must be sorted for stable reporting.
	for i := 1; i < len(got); i++ {
		if got[i-1] > got[i] {
			t.Errorf("supportedJobTypes() not sorted: %v", got)
		}
	}
}

func TestRunnerRegisterHandler(t *testing.T) {
	source := NewMockJobSource("test", nil)
	config := RunnerConfig{WorkerID: "test"}

	runner := NewRunner(source, nil, config)

	if len(runner.handlers) != 0 {
		t.Errorf("Initial handlers = %d, want 0", len(runner.handlers))
	}

	handler := NewMockJobHandler("TEST", false)
	runner.RegisterHandler(handler)

	if len(runner.handlers) != 1 {
		t.Errorf("After register handlers = %d, want 1", len(runner.handlers))
	}
}

func TestNoOpStreamWriter(t *testing.T) {
	sw := &NoOpStreamWriter{}

	// All methods should return nil and not panic
	if err := sw.WriteStart("test"); err != nil {
		t.Errorf("WriteStart error = %v, want nil", err)
	}
	if err := sw.WriteChunk("chunk", 0); err != nil {
		t.Errorf("WriteChunk error = %v, want nil", err)
	}
	if err := sw.WriteEnd(nil); err != nil {
		t.Errorf("WriteEnd error = %v, want nil", err)
	}
	if err := sw.WriteError(errors.New("test"), false); err != nil {
		t.Errorf("WriteError error = %v, want nil", err)
	}
	if err := sw.WriteCancelled("test reason"); err != nil {
		t.Errorf("WriteCancelled error = %v, want nil", err)
	}
}

func TestRunnerCancelledJobSkipsHandler(t *testing.T) {
	jobs := []*Job{
		{ID: "job-1", Type: "TEST_JOB", Payload: map[string]any{}},
	}

	source := NewMockJobSource("test", jobs)
	source.cancelledJobs = map[string]bool{"job-1": true}

	handler := NewMockJobHandler("TEST_JOB", false)
	handlers := []JobHandler{handler}

	mockStream := &MockStreamWriter{}
	config := RunnerConfig{WorkerID: "test-worker"}
	runner := NewRunner(source, handlers, config)
	runner.WithStreamWriterFactory(func(job *Job) StreamWriter {
		return mockStream
	})

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	// Handler should NOT have executed
	if len(handler.ExecutedJobs()) != 0 {
		t.Errorf("Expected 0 executed jobs, got %d", len(handler.ExecutedJobs()))
	}
	// Job should be acked (removed from queue)
	if len(source.AckedJobs()) != 1 {
		t.Errorf("Expected 1 acked job, got %d", len(source.AckedJobs()))
	}
	// Cancelled event should have been written
	if !mockStream.cancelled {
		t.Error("Expected WriteCancelled to be called")
	}
}

// TestRunnerActivityCallback tests that the activity callback is invoked during job processing
func TestRunnerActivityCallback(t *testing.T) {
	jobs := []*Job{
		{ID: "job-1", Type: "TEST_JOB", Payload: map[string]any{}},
	}

	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler("TEST_JOB", false)
	handlers := []JobHandler{handler}

	// Track activity messages
	var activityMessages []struct {
		level string
		msg   string
	}
	var activityMu sync.Mutex

	config := RunnerConfig{
		WorkerID: "test-worker",
		ActivityFn: func(level, msg string) {
			activityMu.Lock()
			activityMessages = append(activityMessages, struct {
				level string
				msg   string
			}{level, msg})
			activityMu.Unlock()
		},
	}

	runner := NewRunner(source, handlers, config)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	runner.Run(ctx)

	// Check that activity callback was called
	activityMu.Lock()
	msgCount := len(activityMessages)
	activityMu.Unlock()

	if msgCount == 0 {
		t.Error("Activity callback was not called")
	}

	// Check that we have at least the expected message types
	hasInfoMessage := false
	hasSuccessMessage := false

	activityMu.Lock()
	for _, m := range activityMessages {
		if m.level == "info" {
			hasInfoMessage = true
		}
		if m.level == "success" {
			hasSuccessMessage = true
		}
	}
	activityMu.Unlock()

	if !hasInfoMessage {
		t.Error("Expected at least one 'info' level activity message")
	}
	if !hasSuccessMessage {
		t.Error("Expected at least one 'success' level activity message for completed job")
	}
}

// TestRunnerJobRecordCallback tests that the job record callback is invoked on job completion
func TestRunnerJobRecordCallback(t *testing.T) {
	jobs := []*Job{
		{ID: "job-1", Type: "TEST_JOB", Payload: map[string]any{}},
		{ID: "job-2", Type: "FAIL_JOB", Payload: map[string]any{}},
	}

	source := NewMockJobSource("test", jobs)
	successHandler := NewMockJobHandler("TEST_JOB", false)
	failHandler := NewMockJobHandler("FAIL_JOB", true)
	handlers := []JobHandler{successHandler, failHandler}

	// Track job records
	var jobRecords []usage.UsageRecord
	var recordMu sync.Mutex

	config := RunnerConfig{
		WorkerID: "test-worker",
		JobRecordFn: func(record usage.UsageRecord) {
			recordMu.Lock()
			jobRecords = append(jobRecords, record)
			recordMu.Unlock()
		},
	}

	runner := NewRunner(source, handlers, config)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	runner.Run(ctx)

	// Check that job records were created
	recordMu.Lock()
	recordCount := len(jobRecords)
	recordMu.Unlock()

	if recordCount != 2 {
		t.Errorf("Expected 2 job records, got %d", recordCount)
	}

	// Check success record
	recordMu.Lock()
	var successRecord, failRecord usage.UsageRecord
	for _, r := range jobRecords {
		if r.JobID == "job-1" {
			successRecord = r
		}
		if r.JobID == "job-2" {
			failRecord = r
		}
	}
	recordMu.Unlock()

	if successRecord.Status != "success" {
		t.Errorf("Success job status = %s, want success", successRecord.Status)
	}
	if successRecord.ErrorMessage != "" {
		t.Errorf("Success job error = %q, want empty", successRecord.ErrorMessage)
	}
	if successRecord.StartedAt.IsZero() {
		t.Error("Success job started time should not be zero")
	}
	if successRecord.CompletedAt.IsZero() {
		t.Error("Success job completed time should not be zero")
	}
	if successRecord.DurationMs < 0 {
		t.Error("Success job duration should not be negative")
	}

	// Check failed record
	if failRecord.Status != "failed" {
		t.Errorf("Failed job status = %s, want failed", failRecord.Status)
	}
	if failRecord.ErrorMessage == "" {
		t.Error("Failed job error should not be empty")
	}
}

// TestRunnerActivityCallbackOnError tests that activity callback logs errors
func TestRunnerActivityCallbackOnError(t *testing.T) {
	jobs := []*Job{
		{ID: "job-1", Type: "UNKNOWN_JOB", Payload: map[string]any{}},
	}

	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler("OTHER_JOB", false) // Doesn't handle UNKNOWN_JOB
	handlers := []JobHandler{handler}

	var hasErrorMessage bool
	var messageMu sync.Mutex

	config := RunnerConfig{
		WorkerID: "test-worker",
		ActivityFn: func(level, msg string) {
			if level == "error" {
				messageMu.Lock()
				hasErrorMessage = true
				messageMu.Unlock()
			}
		},
	}

	runner := NewRunner(source, handlers, config)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	runner.Run(ctx)

	messageMu.Lock()
	hadError := hasErrorMessage
	messageMu.Unlock()

	if !hadError {
		t.Error("Expected error activity message when no handler found")
	}
}

// TestRunnerConfigActivityFnSetOnNew tests that ActivityFn is set from config
func TestRunnerConfigActivityFnSetOnNew(t *testing.T) {
	source := NewMockJobSource("test", nil)

	activityCalled := false
	config := RunnerConfig{
		WorkerID: "test-worker",
		ActivityFn: func(level, msg string) {
			activityCalled = true
		},
	}

	runner := NewRunner(source, nil, config)

	if runner.activityFn == nil {
		t.Error("activityFn should be set from config")
	}

	// Verify the function is the one we passed
	runner.activityFn("info", "test")
	if !activityCalled {
		t.Error("activityFn should invoke our callback")
	}
}

// TestRunnerConfigJobRecordFnSetOnNew tests that JobRecordFn is set from config
func TestRunnerConfigJobRecordFnSetOnNew(t *testing.T) {
	source := NewMockJobSource("test", nil)

	recordCalled := false
	config := RunnerConfig{
		WorkerID: "test-worker",
		JobRecordFn: func(record usage.UsageRecord) {
			recordCalled = true
		},
	}

	runner := NewRunner(source, nil, config)

	if runner.jobRecordFn == nil {
		t.Error("jobRecordFn should be set from config")
	}

	// Verify the function is the one we passed
	runner.jobRecordFn(usage.UsageRecord{JobID: "test-id", JobType: "test-type", Status: "success"})
	if !recordCalled {
		t.Error("jobRecordFn should invoke our callback")
	}
}

// TestRunnerLogWithoutActivityFn tests log method falls back to stdout when no callback
func TestRunnerLogWithoutActivityFn(t *testing.T) {
	source := NewMockJobSource("test", nil)
	config := RunnerConfig{
		WorkerID: "test-worker",
		// No ActivityFn set - should use default stdout/stderr
	}

	runner := NewRunner(source, nil, config)

	// This should not panic even without ActivityFn
	runner.log("info", "test message %s", "arg")
	runner.log("error", "error message")
	runner.log("warning", "warning message")
}

// TestRunnerRecordJobWithoutCallback tests recordJob is no-op without callback
func TestRunnerRecordJobWithoutCallback(t *testing.T) {
	source := NewMockJobSource("test", nil)
	config := RunnerConfig{
		WorkerID: "test-worker",
		// No JobRecordFn set
	}

	runner := NewRunner(source, nil, config)

	// This should not panic even without JobRecordFn
	runner.recordJob(usage.UsageRecord{JobID: "test-id", JobType: "test-type", Status: "success"})
}

// --- target_node filter tests ---

// TestRunnerTargetNodeMismatchSkipsJob verifies that a job with a target_node
// that doesn't match this runner's NodeID is acknowledged and skipped without
// executing the handler or writing to the stream.
func TestRunnerTargetNodeMismatchSkipsJob(t *testing.T) {
	jobs := []*Job{
		{ID: "job-1", Type: "TEST_JOB", Payload: map[string]any{
			"target_node": "999",
			"command":     "hostname",
		}},
	}

	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler("TEST_JOB", false)

	mockStream := &MockStreamWriter{}
	config := RunnerConfig{
		WorkerID: "test-worker",
		NodeID:   "1008", // This node's ID -- doesn't match target_node "999"
	}
	runner := NewRunner(source, []JobHandler{handler}, config)
	runner.WithStreamWriterFactory(func(job *Job) StreamWriter {
		return mockStream
	})

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	// Handler should NOT have executed
	if len(handler.ExecutedJobs()) != 0 {
		t.Errorf("Expected 0 executed jobs, got %d", len(handler.ExecutedJobs()))
	}
	// Job should be acked (removed from this consumer's pending entries)
	if len(source.AckedJobs()) != 1 {
		t.Errorf("Expected 1 acked job, got %d", len(source.AckedJobs()))
	}
	// Stream should NOT have been written to (the correct node produces the result)
	if mockStream.started || mockStream.ended || mockStream.errored || mockStream.cancelled {
		t.Error("Stream writer should not be called for skipped jobs")
	}
}

// TestRunnerTargetNodeMatchProcessesJob verifies that a job with a target_node
// matching this runner's NodeID is processed normally.
func TestRunnerTargetNodeMatchProcessesJob(t *testing.T) {
	jobs := []*Job{
		{ID: "job-1", Type: "TEST_JOB", Payload: map[string]any{
			"target_node": "1008",
			"command":     "hostname",
		}},
	}

	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler("TEST_JOB", false)

	config := RunnerConfig{
		WorkerID: "test-worker",
		NodeID:   "1008", // Matches target_node
	}
	runner := NewRunner(source, []JobHandler{handler}, config)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	// Handler should have executed
	if len(handler.ExecutedJobs()) != 1 {
		t.Errorf("Expected 1 executed job, got %d", len(handler.ExecutedJobs()))
	}
	// Job should be acked (successful)
	if len(source.AckedJobs()) != 1 {
		t.Errorf("Expected 1 acked job, got %d", len(source.AckedJobs()))
	}
}

// TestRunnerTargetNodeEmptyProcessesJob verifies that a job without a
// target_node field (broadcast job) is processed normally.
func TestRunnerTargetNodeEmptyProcessesJob(t *testing.T) {
	jobs := []*Job{
		{ID: "job-1", Type: "TEST_JOB", Payload: map[string]any{
			"command": "hostname",
		}},
	}

	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler("TEST_JOB", false)

	config := RunnerConfig{
		WorkerID: "test-worker",
		NodeID:   "1008",
	}
	runner := NewRunner(source, []JobHandler{handler}, config)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	// Handler should have executed (no target_node means broadcast)
	if len(handler.ExecutedJobs()) != 1 {
		t.Errorf("Expected 1 executed job, got %d", len(handler.ExecutedJobs()))
	}
}

// TestRunnerTargetNodeEmptyStringProcessesJob verifies that a job with
// target_node set to an empty string is treated as a broadcast.
func TestRunnerTargetNodeEmptyStringProcessesJob(t *testing.T) {
	jobs := []*Job{
		{ID: "job-1", Type: "TEST_JOB", Payload: map[string]any{
			"target_node": "",
			"command":     "hostname",
		}},
	}

	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler("TEST_JOB", false)

	config := RunnerConfig{
		WorkerID: "test-worker",
		NodeID:   "1008",
	}
	runner := NewRunner(source, []JobHandler{handler}, config)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	if len(handler.ExecutedJobs()) != 1 {
		t.Errorf("Expected 1 executed job, got %d", len(handler.ExecutedJobs()))
	}
}

// TestRunnerNodeIDEmptyDeclinesAddressedJob is the regression test for
// citadel-cli#654. A node that could not resolve its Headscale ID must NOT
// execute a job addressed to some other node.
//
// The filter used to be gated on NodeID != "", so an unidentified node matched
// nothing and ran every addressed job it read off a shared stream -- executing
// on the wrong machine work the operator had aimed at a specific one. This
// asserts on the HANDLER (the job never runs), not merely on the ack, because
// acking a job we also executed would be the very bug.
func TestRunnerNodeIDEmptyDeclinesAddressedJob(t *testing.T) {
	jobs := []*Job{
		{ID: "job-1", Type: "TEST_JOB", Payload: map[string]any{
			"target_node": "999",
			"command":     "hostname",
		}},
	}

	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler("TEST_JOB", false)

	config := RunnerConfig{
		WorkerID: "test-worker",
		NodeID:   "", // Empty -- Headscale ID not resolved
	}
	runner := NewRunner(source, []JobHandler{handler}, config)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	if got := len(handler.ExecutedJobs()); got != 0 {
		t.Errorf("Expected 0 executed jobs (an unidentified node must not claim addressed work), got %d", got)
	}
	acked := source.AckedJobs()
	if len(acked) != 1 || acked[0].ID != "job-1" {
		t.Errorf("Expected the declined job to be acked so it leaves this node's pending list, got %d ack(s)", len(acked))
	}
}

// TestRunnerNodeIDEmptyStillRunsUntargetedJob pins the other half of #654: the
// fail-closed change must cost nothing for ORG-WIDE work. A job with no
// target_node is addressed to nobody in particular, so an unidentified node is
// still a legitimate server for it. Without this, "fail closed on identity"
// would silently become "an unidentified node serves nothing at all".
func TestRunnerNodeIDEmptyStillRunsUntargetedJob(t *testing.T) {
	jobs := []*Job{
		{ID: "job-1", Type: "TEST_JOB", Payload: map[string]any{"command": "hostname"}},
	}

	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler("TEST_JOB", false)

	config := RunnerConfig{
		WorkerID: "test-worker",
		NodeID:   "", // Empty -- Headscale ID not resolved
	}
	runner := NewRunner(source, []JobHandler{handler}, config)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	if got := len(handler.ExecutedJobs()); got != 1 {
		t.Errorf("Expected 1 executed job (untargeted work is still ours to serve), got %d", got)
	}
}

// TestRunnerTargetNodeMismatchNoUsageRecord verifies that skipped jobs do not
// produce usage records (which would attribute work to the wrong node).
func TestRunnerTargetNodeMismatchNoUsageRecord(t *testing.T) {
	jobs := []*Job{
		{ID: "job-1", Type: "TEST_JOB", Payload: map[string]any{
			"target_node": "999",
		}},
	}

	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler("TEST_JOB", false)

	var recordCount int
	config := RunnerConfig{
		WorkerID: "test-worker",
		NodeID:   "1008",
		JobRecordFn: func(record usage.UsageRecord) {
			recordCount++
		},
	}
	runner := NewRunner(source, []JobHandler{handler}, config)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	if recordCount != 0 {
		t.Errorf("Expected 0 usage records for skipped job, got %d", recordCount)
	}
}

// TestRunnerServiceStartPublishesTerminalEndOnSuccess pins the fix for
// citadel-cli#559: a SERVICE_START that completes successfully must publish
// exactly one terminal "end" event to stream:v1:{jobId} -- the backend
// subscribes BEFORE dispatch and waits on this event to short-circuit its
// slow poll-based fallback. Also guards against a double-publish (end AND
// error both firing for the same outcome).
func TestRunnerServiceStartPublishesTerminalEndOnSuccess(t *testing.T) {
	jobs := []*Job{
		{ID: "job-1", Type: JobTypeServiceStart, Payload: map[string]any{"service": "vllm"}},
	}

	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler(JobTypeServiceStart, false) // succeeds
	config := RunnerConfig{WorkerID: "test-worker", AgentVersion: "v2.112.0"}

	runner := NewRunner(source, []JobHandler{handler}, config)

	stream := &MockStreamWriter{}
	runner.WithStreamWriterFactory(func(job *Job) StreamWriter { return stream })

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	if !stream.ended {
		t.Error("expected a terminal 'end' event to be published for a successful SERVICE_START")
	}
	if stream.errored {
		t.Error("a successful SERVICE_START must not also publish a terminal error event (exactly one terminal event)")
	}
	if len(source.AckedJobs()) != 1 {
		t.Errorf("Acked jobs = %d, want 1", len(source.AckedJobs()))
	}
	if len(source.NackedJobs()) != 0 {
		t.Errorf("Nacked jobs = %d, want 0", len(source.NackedJobs()))
	}
}

// TestRunnerServiceStartPublishesTerminalErrorOnFailure is the failure-side
// counterpart of the above: a SERVICE_START whose handler fails must publish
// exactly one terminal "error" event, not silently Nack with nothing on the
// stream.
func TestRunnerServiceStartPublishesTerminalErrorOnFailure(t *testing.T) {
	jobs := []*Job{
		{ID: "job-1", Type: JobTypeServiceStart, Payload: map[string]any{"service": "vllm"}},
	}

	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler(JobTypeServiceStart, true) // fails
	config := RunnerConfig{WorkerID: "test-worker", AgentVersion: "v2.112.0"}

	runner := NewRunner(source, []JobHandler{handler}, config)

	stream := &MockStreamWriter{}
	runner.WithStreamWriterFactory(func(job *Job) StreamWriter { return stream })

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	if !stream.errored {
		t.Error("expected a terminal error event to be published for a failed SERVICE_START")
	}
	if stream.ended {
		t.Error("a failed SERVICE_START must not also publish a terminal end event (exactly one terminal event)")
	}
	if stream.erroredErr == nil {
		t.Fatal("expected a non-nil error on the published terminal event")
	}
	if len(source.NackedJobs()) != 1 {
		t.Errorf("Nacked jobs = %d, want 1", len(source.NackedJobs()))
	}
}

// TestRunnerServiceStartLogsWarningWhenTerminalEndPublishFails pins the actual
// behavioral change in citadel-cli#559: previously the success path discarded
// stream.WriteEnd's return value entirely, so a failed publish to
// stream:v1:{jobId} was invisible -- no log, no signal anywhere. This test
// forces WriteEnd to fail and asserts (a) the runner now logs a warning about
// it, and (b) the job still completes normally (Acked, not silently dropped)
// despite the publish failure -- the node's own bookkeeping must not regress
// just because the stream publish did.
func TestRunnerServiceStartLogsWarningWhenTerminalEndPublishFails(t *testing.T) {
	jobs := []*Job{
		{ID: "job-1", Type: JobTypeServiceStart, Payload: map[string]any{"service": "vllm"}},
	}

	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler(JobTypeServiceStart, false) // succeeds

	var activityMu sync.Mutex
	var activityMessages []string
	config := RunnerConfig{
		WorkerID:     "test-worker",
		AgentVersion: "v2.112.0",
		ActivityFn: func(level, msg string) {
			activityMu.Lock()
			activityMessages = append(activityMessages, level+": "+msg)
			activityMu.Unlock()
		},
	}

	runner := NewRunner(source, []JobHandler{handler}, config)

	stream := &MockStreamWriter{WriteEndErr: errors.New("simulated publish failure (network blip)")}
	runner.WithStreamWriterFactory(func(job *Job) StreamWriter { return stream })

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	if !stream.ended {
		t.Error("expected the runner to have attempted the terminal 'end' publish")
	}

	activityMu.Lock()
	messages := append([]string(nil), activityMessages...)
	activityMu.Unlock()

	foundWarning := false
	for _, m := range messages {
		if strings.Contains(m, "warning") && strings.Contains(m, "Failed to publish terminal end event") && strings.Contains(m, "job-1") {
			foundWarning = true
			break
		}
	}
	if !foundWarning {
		t.Errorf("expected a warning log about the failed terminal-end publish, got messages: %v", messages)
	}

	// Despite the publish failure, the job itself succeeded on the node and
	// must still be Acked -- the publish failure must not turn into a job
	// failure or a silently dropped job.
	if len(source.AckedJobs()) != 1 {
		t.Errorf("Acked jobs = %d, want 1 (publish failure must not block Ack of a locally-successful job)", len(source.AckedJobs()))
	}
	if len(source.NackedJobs()) != 0 {
		t.Errorf("Nacked jobs = %d, want 0", len(source.NackedJobs()))
	}
}

// TestRunnerServiceStartLogsWarningWhenTerminalErrorPublishFails is the
// failure-side counterpart: previously stream.WriteError's return value was
// discarded on the generic handler-failure path too. Forces WriteError to
// fail and asserts the runner logs a warning and still Nacks the job.
func TestRunnerServiceStartLogsWarningWhenTerminalErrorPublishFails(t *testing.T) {
	jobs := []*Job{
		{ID: "job-1", Type: JobTypeServiceStart, Payload: map[string]any{"service": "vllm"}},
	}

	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler(JobTypeServiceStart, true) // fails

	var activityMu sync.Mutex
	var activityMessages []string
	config := RunnerConfig{
		WorkerID:     "test-worker",
		AgentVersion: "v2.112.0",
		ActivityFn: func(level, msg string) {
			activityMu.Lock()
			activityMessages = append(activityMessages, level+": "+msg)
			activityMu.Unlock()
		},
	}

	runner := NewRunner(source, []JobHandler{handler}, config)

	stream := &MockStreamWriter{WriteErrorErr: errors.New("simulated publish failure (network blip)")}
	runner.WithStreamWriterFactory(func(job *Job) StreamWriter { return stream })

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	if !stream.errored {
		t.Error("expected the runner to have attempted the terminal error publish")
	}

	activityMu.Lock()
	messages := append([]string(nil), activityMessages...)
	activityMu.Unlock()

	foundWarning := false
	for _, m := range messages {
		if strings.Contains(m, "warning") && strings.Contains(m, "Failed to publish terminal error event") && strings.Contains(m, "job-1") {
			foundWarning = true
			break
		}
	}
	if !foundWarning {
		t.Errorf("expected a warning log about the failed terminal-error publish, got messages: %v", messages)
	}

	// The job itself failed on the node and must still be Nacked, regardless
	// of whether the stream publish also failed.
	if len(source.NackedJobs()) != 1 {
		t.Errorf("Nacked jobs = %d, want 1 (publish failure must not block Nack of a locally-failed job)", len(source.NackedJobs()))
	}
	if len(source.AckedJobs()) != 0 {
		t.Errorf("Acked jobs = %d, want 0", len(source.AckedJobs()))
	}
}

// TestRunnerNoGPUSlotsNacksWithoutHandlerExecution pins the CURRENT (deliberately
// unchanged) behavior of the GPU-slot-exhaustion path FOR A GENUINELY GPU-BOUND
// JOB TYPE: the job is Nacked for redelivery without running the handler. This
// Nack redelivers the same job ID, so a caller streaming this attempt would need
// to already treat a Nack as non-terminal -- unlike a genuine terminal outcome
// (success/failure), there is no terminal-event contract for a will-be-retried
// attempt. See the PR for citadel-cli#559 for why a terminal-event publish was
// deliberately NOT added here (it risks turning a transparent retry into a
// reported failure if the backend treats any published error as final).
//
// Uses JobTypeLLMInference (a real GPU-bound type per gpuBoundJobTypes) rather
// than an arbitrary "TEST_JOB" -- citadel-cli#825 scoped the GPU-slot gate to
// GPU-bound job types only, so a made-up type would no longer exercise this
// path at all. See TestRunnerNonGPUJobSkipsGPUSlotGate for the non-GPU case.
func TestRunnerNoGPUSlotsNacksWithoutHandlerExecution(t *testing.T) {
	jobs := []*Job{
		{ID: "job-1", Type: JobTypeLLMInference, Payload: map[string]any{}},
	}

	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler(JobTypeLLMInference, false)
	config := RunnerConfig{
		WorkerID:   "test-worker",
		GPUTracker: NewGPUTracker(0), // zero slots: every Acquire() fails
	}

	runner := NewRunner(source, []JobHandler{handler}, config)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	if len(handler.ExecutedJobs()) != 0 {
		t.Errorf("handler should not run when no GPU slot is available, got %d executions", len(handler.ExecutedJobs()))
	}
	if len(source.NackedJobs()) != 1 {
		t.Errorf("Nacked jobs = %d, want 1", len(source.NackedJobs()))
	}
}

// TestRunnerNonGPUJobSkipsGPUSlotGate is the regression test for citadel-cli#825.
// It models the ACTUAL production scenario the issue describes: 1 GPU, but
// MaxConcurrency raised above the GPU count (2), and the sole GPU slot already
// held by an in-flight inference job (simulated by pre-acquiring it, rather than
// racing a real concurrent job -- this pins the "more in-flight than GPU slots"
// state directly instead of depending on goroutine scheduling). Under exactly
// that contention, a non-GPU-bound job like SERVICE_START must NOT be routed
// through the GPU-slot acquire/Nack path at all. Before the fix, this Nacked
// with zero published terminal events -- a SERVICE_START would vanish from the
// backend's stream:v1:{jobId} waiter with no success, failure, or even a retry
// signal it could distinguish from a dead node. See
// TestRunnerGPUJobStillNacksUnderRealContention for proof the genuine GPU path
// is unchanged under the identical setup.
func TestRunnerNonGPUJobSkipsGPUSlotGate(t *testing.T) {
	tracker := NewGPUTracker(1) // 1 GPU
	if _, ok := tracker.Acquire(); !ok {
		t.Fatal("precondition: expected to acquire the tracker's only slot")
	} // now held by a simulated in-flight inference job, mirroring MaxConcurrency > GPU count

	jobs := []*Job{
		{ID: "job-1", Type: JobTypeServiceStart, Payload: map[string]any{}},
	}

	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler(JobTypeServiceStart, false)
	config := RunnerConfig{
		WorkerID:       "test-worker",
		MaxConcurrency: 2, // > GPU count (1) -- the exact operator config #825 describes
		GPUTracker:     tracker,
	}

	runner := NewRunner(source, []JobHandler{handler}, config)

	stream := &MockStreamWriter{}
	runner.WithStreamWriterFactory(func(job *Job) StreamWriter { return stream })

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	if len(handler.ExecutedJobs()) != 1 {
		t.Errorf("handler should run despite the GPU slot being held (non-GPU job type), got %d executions", len(handler.ExecutedJobs()))
	}
	if len(source.NackedJobs()) != 0 {
		t.Errorf("Nacked jobs = %d, want 0 -- a non-GPU job must never be Nacked by GPU-slot contention", len(source.NackedJobs()))
	}
	if len(source.AckedJobs()) != 1 {
		t.Errorf("Acked jobs = %d, want 1", len(source.AckedJobs()))
	}
	if !stream.ended {
		t.Error("expected a terminal WriteEnd for the successful non-GPU job")
	}
}

// TestRunnerGPUJobStillNacksUnderRealContention proves #825's fix did not
// regress the genuine GPU-bound path: under the identical contention setup as
// TestRunnerNonGPUJobSkipsGPUSlotGate (1 GPU slot, already held, MaxConcurrency
// raised above the GPU count), a real inference job (JobTypeLLMInference) still
// hits the GPU-slot gate and is Nacked without running the handler -- exactly
// the pre-#825 behavior, just now scoped to job types that actually need it.
func TestRunnerGPUJobStillNacksUnderRealContention(t *testing.T) {
	tracker := NewGPUTracker(1)
	if _, ok := tracker.Acquire(); !ok {
		t.Fatal("precondition: expected to acquire the tracker's only slot")
	}

	jobs := []*Job{
		{ID: "job-1", Type: JobTypeLLMInference, Payload: map[string]any{}},
	}

	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler(JobTypeLLMInference, false)
	config := RunnerConfig{
		WorkerID:       "test-worker",
		MaxConcurrency: 2,
		GPUTracker:     tracker,
	}

	runner := NewRunner(source, []JobHandler{handler}, config)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	if len(handler.ExecutedJobs()) != 0 {
		t.Errorf("handler should not run when the sole GPU slot is already held, got %d executions", len(handler.ExecutedJobs()))
	}
	if len(source.NackedJobs()) != 1 {
		t.Errorf("Nacked jobs = %d, want 1", len(source.NackedJobs()))
	}
}

// flakyThenSucceedsHandler fails on the first delivered attempt
// (job.Metadata.Attempts <= 1) and succeeds on any later attempt. Combined
// with MockJobSource's requeueOnNack, this lets a test drive a real
// transient-fail-then-retry-succeeds sequence through Runner.processJob
// twice for the SAME job id, the exact shape of issue #826's bug.
type flakyThenSucceedsHandler struct {
	jobType   string
	mu        sync.Mutex
	execCount int
}

func (h *flakyThenSucceedsHandler) CanHandle(jobType string) bool { return h.jobType == jobType }

func (h *flakyThenSucceedsHandler) Execute(ctx context.Context, job *Job, stream StreamWriter) (*JobResult, error) {
	h.mu.Lock()
	h.execCount++
	h.mu.Unlock()

	if job.Metadata.Attempts <= 1 {
		err := errors.New("transient failure")
		return &JobResult{Status: JobStatusFailure, Error: err}, err
	}
	return &JobResult{Status: JobStatusSuccess, Output: map[string]any{"ok": true}}, nil
}

func (h *flakyThenSucceedsHandler) ExecCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.execCount
}

// TestRunnerTransientFailureThenSuccessPublishesExactlyOneEndEvent is issue
// #826's core regression test. Before the fix, processJob published a
// terminal "error" unconditionally before every Nack -- including a Nack that
// gets redelivered and later succeeds -- so a job that failed transiently and
// then succeeded on retry published BOTH an "error" and an "end" on the same
// stream:v1:{jobId}, violating "exactly one terminal event per job id".
//
// job-1's first delivery carries Metadata{Attempts:1, MaxAttempts:3} (so
// willRetry is true: another attempt is still within budget) and the handler
// fails. MockJobSource's requeueOnNack redelivers it as Attempts:2, on which
// the handler succeeds. The SAME MockStreamWriter instance is used for both
// dispatches (job id is stable), so endCount/errorCount are cumulative across
// the whole retry sequence.
func TestRunnerTransientFailureThenSuccessPublishesExactlyOneEndEvent(t *testing.T) {
	jobType := "FLAKY_JOB"
	jobs := []*Job{
		{
			ID:      "job-1",
			Type:    jobType,
			Payload: map[string]any{},
			Metadata: JobMetadata{
				Attempts:    1,
				MaxAttempts: 3,
			},
		},
	}

	source := NewMockJobSource("test", jobs)
	source.requeueOnNack = true
	handler := &flakyThenSucceedsHandler{jobType: jobType}
	config := RunnerConfig{WorkerID: "test-worker"}

	runner := NewRunner(source, []JobHandler{handler}, config)

	stream := &MockStreamWriter{}
	runner.WithStreamWriterFactory(func(job *Job) StreamWriter { return stream })

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	if handler.ExecCount() != 2 {
		t.Fatalf("handler executions = %d, want 2 (fail once, then succeed on retry)", handler.ExecCount())
	}
	if stream.endCount != 1 {
		t.Errorf("endCount = %d, want 1", stream.endCount)
	}
	if stream.errorCount != 0 {
		t.Errorf("errorCount = %d, want 0 (the transient failure must not publish a terminal error)", stream.errorCount)
	}
	if len(source.NackedJobs()) != 1 {
		t.Errorf("Nacked jobs = %d, want 1 (the transient failure)", len(source.NackedJobs()))
	}
	if len(source.AckedJobs()) != 1 {
		t.Errorf("Acked jobs = %d, want 1 (the eventual success)", len(source.AckedJobs()))
	}
}

// TestRunnerExhaustedRetriesPublishesExactlyOneErrorEvent is the failure-side
// counterpart: a job on its FINAL allowed attempt (Attempts+1 == MaxAttempts,
// so willRetry is false -- no further redelivery will ever reach a handler)
// must still publish exactly one terminal error, so a job that exhausts its
// retries reports failure once rather than silently (see willRetry's doc
// comment on why MaxAttempts>0 is what makes this attempt "final" rather than
// "unknown").
func TestRunnerExhaustedRetriesPublishesExactlyOneErrorEvent(t *testing.T) {
	jobType := "ALWAYS_FAILS_JOB"
	jobs := []*Job{
		{
			ID:      "job-1",
			Type:    jobType,
			Payload: map[string]any{},
			Metadata: JobMetadata{
				Attempts:    2, // final dispatched attempt: 2+1 == MaxAttempts
				MaxAttempts: 3,
			},
		},
	}

	source := NewMockJobSource("test", jobs)
	// requeueOnNack left false: even if set, willRetry(job) is false here, so
	// no redelivery would happen regardless -- this is the exhausted case.
	handler := NewMockJobHandler(jobType, true) // always fails
	config := RunnerConfig{WorkerID: "test-worker"}

	runner := NewRunner(source, []JobHandler{handler}, config)

	stream := &MockStreamWriter{}
	runner.WithStreamWriterFactory(func(job *Job) StreamWriter { return stream })

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	if stream.errorCount != 1 {
		t.Errorf("errorCount = %d, want 1 (the exhausted final attempt must still report failure)", stream.errorCount)
	}
	if stream.endCount != 0 {
		t.Errorf("endCount = %d, want 0", stream.endCount)
	}
	if len(source.NackedJobs()) != 1 {
		t.Errorf("Nacked jobs = %d, want 1", len(source.NackedJobs()))
	}
}

// TestRunnerFailureWithNoRetrySignalPublishesTerminalError pins the
// conservative fallback in willRetry: a job with no populated
// Attempts/MaxAttempts metadata (MaxAttempts == 0, e.g. an APISource job --
// the AceTeam Redis API proxy exposes no per-message delivery count -- or any
// job predating this signal) is treated as "unknown, assume terminal" and
// still publishes on a generic failure, exactly matching pre-#826 behavior.
// This is also what TestRunnerServiceStartPublishesTerminalErrorOnFailure
// already relies on; this test names the reason explicitly.
func TestRunnerFailureWithNoRetrySignalPublishesTerminalError(t *testing.T) {
	jobs := []*Job{
		{ID: "job-1", Type: JobTypeServiceStart, Payload: map[string]any{"service": "vllm"}},
	}

	source := NewMockJobSource("test", jobs)
	handler := NewMockJobHandler(JobTypeServiceStart, true) // fails
	config := RunnerConfig{WorkerID: "test-worker"}

	runner := NewRunner(source, []JobHandler{handler}, config)

	stream := &MockStreamWriter{}
	runner.WithStreamWriterFactory(func(job *Job) StreamWriter { return stream })

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	if stream.errorCount != 1 {
		t.Errorf("errorCount = %d, want 1 (no retry signal must default to publishing, not suppressing)", stream.errorCount)
	}
}

// blockingJobHandler blocks in Execute until release is closed or ctx is
// cancelled, calling onStart the first time Execute begins. Used by
// TestRunnerLongSessionJobDoesNotBlockOtherJobs (citadel-cli#489) to hold a
// MEETING_JOIN job in flight while asserting a later job still completes.
// fileIndexCapsDecl is an embeddable FILE_INDEX capability declaration for test
// handlers that stand in for the real jobs.FileIndexHandler (citadel-cli#1287):
// the dedicated heavy lane, the cooperative mid-job cancel watch, and the long
// watchdog tier, with a HANDLER-signed index work receipt.
type fileIndexCapsDecl struct{}

func (fileIndexCapsDecl) DeclaredCapabilities(jt string) (jobhandlers.JobCapabilities, bool) {
	if jt != JobTypeFileIndex {
		return jobhandlers.JobCapabilities{}, false
	}
	return jobhandlers.JobCapabilities{
		CooperativeCancel: true,
		Lane:              jobhandlers.LaneHeavy,
		Deadline:          jobhandlers.DeadlineLong,
		WorkActions:       []string{jobhandlers.WorkActionIndex},
		ReceiptOwner:      jobhandlers.ReceiptOwnerHandler,
	}, true
}

type blockingJobHandler struct {
	jobType string
	onStart func()
	release chan struct{}
	// caps, when set, is the capability declaration this fake handler reports for
	// its job type (citadel-cli#1287). nil declares nothing (pre-#1287 default).
	caps *jobhandlers.JobCapabilities

	mu       sync.Mutex
	executed []*Job
}

func (h *blockingJobHandler) CanHandle(jobType string) bool { return h.jobType == jobType }

// DeclaredCapabilities lets a blockingJobHandler act as the "fake
// capability-declaring handler" the #1287 acceptance test needs.
func (h *blockingJobHandler) DeclaredCapabilities(jt string) (jobhandlers.JobCapabilities, bool) {
	if h.caps != nil && jt == h.jobType {
		return *h.caps, true
	}
	return jobhandlers.JobCapabilities{}, false
}

func (h *blockingJobHandler) Execute(ctx context.Context, job *Job, stream StreamWriter) (*JobResult, error) {
	h.mu.Lock()
	h.executed = append(h.executed, job)
	h.mu.Unlock()

	if h.onStart != nil {
		h.onStart()
	}

	select {
	case <-h.release:
		return &JobResult{Status: JobStatusSuccess, Output: map[string]any{"ok": true}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (h *blockingJobHandler) ExecutedJobs() []*Job {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.executed
}

// keyedStreamWriterFactory hands out one MockStreamWriter per job ID, so a
// test with multiple in-flight jobs can inspect each job's terminal events
// independently.
type keyedStreamWriterFactory struct {
	mu      sync.Mutex
	writers map[string]*MockStreamWriter
}

func newKeyedStreamWriterFactory() *keyedStreamWriterFactory {
	return &keyedStreamWriterFactory{writers: make(map[string]*MockStreamWriter)}
}

func (f *keyedStreamWriterFactory) factory(job *Job) StreamWriter {
	f.mu.Lock()
	defer f.mu.Unlock()
	w, ok := f.writers[job.ID]
	if !ok {
		w = &MockStreamWriter{}
		f.writers[job.ID] = w
	}
	return w
}

func (f *keyedStreamWriterFactory) get(jobID string) *MockStreamWriter {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writers[jobID]
}

func jobIDs(jobs []*Job) []string {
	ids := make([]string, len(jobs))
	for i, j := range jobs {
		ids[i] = j.ID
	}
	return ids
}

// TestRunnerLongSessionJobDoesNotBlockOtherJobs is the regression test for
// citadel-cli#489: on a maxConcurrency=1 node (the GPU-less default that
// cmd/work.go picks), a long-session job type (MEETING_JOIN, per
// longSessionJobTypes in deadline.go) must not occupy the node's only
// sequential slot for the length of a multi-hour meeting and starve every
// other poll cycle. It should now dispatch on its own always-async goroutine,
// independent of maxConcurrency, so a job queued right behind it is fetched
// and completed while the meeting is still in flight -- and it must still run
// through the same per-job machinery (watchdog/deadline, terminal-event
// publishing, WorkerState in-flight accounting, ack) as every other job.
func TestRunnerLongSessionJobDoesNotBlockOtherJobs(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once

	meetingHandler := &blockingJobHandler{
		jobType: JobTypeMeetingJoin,
		onStart: func() { startOnce.Do(func() { close(started) }) },
		release: release,
	}
	shellHandler := NewMockJobHandler(JobTypeShellCommand, false)

	jobs := []*Job{
		{ID: "meeting-1", Type: JobTypeMeetingJoin, Payload: map[string]any{}},
		{ID: "shell-1", Type: JobTypeShellCommand, Payload: map[string]any{}},
	}
	source := NewMockJobSource("test", jobs)
	state := NewWorkerState()
	config := RunnerConfig{
		WorkerID:       "test-worker",
		MaxConcurrency: 1, // the GPU-less default that triggers #489's head-of-line blocking
		State:          state,
	}
	runner := NewRunner(source, []JobHandler{meetingHandler, shellHandler}, config)

	streams := newKeyedStreamWriterFactory()
	runner.WithStreamWriterFactory(streams.factory)

	// A short caller deadline is now correctly refused before a meeting starts.
	// This fixture has explicit per-step waits and cancels its worker at exit.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runDone := make(chan struct{})
	go func() {
		runner.Run(ctx)
		close(runDone)
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("MEETING_JOIN handler never started")
	}

	// While the meeting job is still blocked in its handler, the shell job
	// must still be fetched and dispatched -- the core #489 assertion. Before
	// the fix, MEETING_JOIN ran inline on the sole sequential slot and
	// SHELL_COMMAND was never even fetched until the meeting finished.
	deadline := time.Now().Add(2 * time.Second)
	var shellDispatched bool
	for time.Now().Before(deadline) {
		if len(shellHandler.ExecutedJobs()) >= 1 {
			shellDispatched = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !shellDispatched {
		t.Fatal("SHELL_COMMAND was not dispatched while MEETING_JOIN was still in flight (head-of-line blocking regression)")
	}

	// Give the shell job's terminal ack a moment to land.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(source.AckedJobs()) >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	acked := source.AckedJobs()
	if len(acked) != 1 || acked[0].ID != "shell-1" {
		t.Fatalf("expected exactly shell-1 to be acked while the meeting job is blocked, got %v", jobIDs(acked))
	}

	shellStream := streams.get("shell-1")
	if shellStream == nil || !shellStream.ended {
		t.Error("expected a terminal WriteEnd for the shell job")
	}

	meetingStream := streams.get("meeting-1")
	if meetingStream == nil || !meetingStream.started {
		t.Error("expected the meeting job's handler to have published WriteStart")
	}
	if meetingStream != nil && meetingStream.ended {
		t.Error("meeting job should not have a terminal event yet -- its handler is still blocked")
	}

	// In-flight accounting (WorkerState, #548 self-heal / liveness) must still
	// reflect the blocked meeting job even though it's on the async lane.
	if snap := state.Snapshot(); snap.InFlight < 1 {
		t.Errorf("WorkerState.InFlight = %d, want >= 1 while MEETING_JOIN is still running", snap.InFlight)
	}

	// Release the meeting handler so it can finish through the normal success
	// path, and wait for it to actually be acked -- deliberately BEFORE
	// cancelling the context below, so the handler's select always picks the
	// (already-closed) release channel rather than racing it against ctx.Done().
	close(release)

	deadline = time.Now().Add(2 * time.Second)
	var meetingAcked bool
	for time.Now().Before(deadline) {
		for _, j := range source.AckedJobs() {
			if j.ID == "meeting-1" {
				meetingAcked = true
			}
		}
		if meetingAcked {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !meetingAcked {
		t.Fatal("meeting-1 was not acked after releasing its handler")
	}

	if len(meetingHandler.ExecutedJobs()) != 1 {
		t.Fatalf("meeting handler executions = %d, want 1", len(meetingHandler.ExecutedJobs()))
	}
	if meetingStream := streams.get("meeting-1"); meetingStream == nil || !meetingStream.ended {
		t.Error("expected a terminal WriteEnd for the meeting job after it completed")
	}

	// Both jobs are acked; cancel rather than wait out the full 5s timeout so
	// the test doesn't need to sit through it just to observe clean shutdown.
	cancel()
	select {
	case <-runDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Run() did not return after the context was cancelled")
	}
	// Ack is published before dispatchLane's deferred exitJob decrements the
	// in-flight count. Run joins those goroutines, so only its return proves
	// their final bookkeeping is complete; observing Ack alone does not.
	if snap := state.Snapshot(); snap.InFlight != 0 {
		t.Errorf("WorkerState.InFlight = %d, want 0 after both jobs finished", snap.InFlight)
	}
}

// TestRunnerGPUBoundJobDoesNotBlockOtherJobs is the regression test for
// citadel-cli#903 Stage 1: on a maxConcurrency=1 node with a GPU tracker
// (the incident node -- a discrete GPU, so cmd/work.go constructs
// a non-nil r.gpuTracker), a GPU-bound inference job (llm_inference, per
// gpuBoundJobTypes in gpu_tracker.go) must not occupy the node's only
// sequential slot for the length of the inference call and starve every
// other poll cycle. A newly dispatched targeted job (e.g. FILE_READ_BYTES)
// must be fetched and completed while the inference job is still in flight
// -- mirroring #489's long-session-job fix, extended here to the GPU-bound
// lane. It must still run through the same per-job machinery
// (watchdog/deadline, terminal-event publishing, WorkerState in-flight
// accounting, ack) as every other job.
//
// A tracker is required here deliberately: the async lane only applies to
// GPU-bound jobs when r.gpuTracker is non-nil (see the nil-tracker gate in
// runner.go and TestRunnerGPUBoundJobsSequentialWithoutTracker, its
// no-tracker counterpart). A single generous slot count keeps the tracker's
// own gate a no-op here so this test isolates the fetch-loop behavior.
func TestRunnerGPUBoundJobDoesNotBlockOtherJobs(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once

	inferenceHandler := &blockingJobHandler{
		jobType: JobTypeLLMInference,
		onStart: func() { startOnce.Do(func() { close(started) }) },
		release: release,
	}
	fileHandler := NewMockJobHandler(JobTypeFileReadBytes, false)

	jobs := []*Job{
		{ID: "inference-1", Type: JobTypeLLMInference, Payload: map[string]any{}},
		{ID: "file-1", Type: JobTypeFileReadBytes, Payload: map[string]any{}},
	}
	source := NewMockJobSource("test", jobs)
	state := NewWorkerState()
	config := RunnerConfig{
		WorkerID:       "test-worker",
		MaxConcurrency: 1,                // the default that triggers #903's head-of-line blocking
		GPUTracker:     NewGPUTracker(1), // single-GPU-node class: a real discrete GPU
		State:          state,
	}
	runner := NewRunner(source, []JobHandler{inferenceHandler, fileHandler}, config)

	streams := newKeyedStreamWriterFactory()
	runner.WithStreamWriterFactory(streams.factory)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	runDone := make(chan struct{})
	go func() {
		runner.Run(ctx)
		close(runDone)
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("llm_inference handler never started")
	}

	// While the inference job is still blocked in its handler, the file job
	// must still be fetched and dispatched -- the core #903 assertion. Before
	// the fix, llm_inference ran inline on the sole sequential slot and
	// FILE_READ_BYTES was never even fetched until the inference finished
	// (reproducing the claim-window fast-fail from a dev node's OCR incident).
	deadline := time.Now().Add(2 * time.Second)
	var fileDispatched bool
	for time.Now().Before(deadline) {
		if len(fileHandler.ExecutedJobs()) >= 1 {
			fileDispatched = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !fileDispatched {
		t.Fatal("FILE_READ_BYTES was not dispatched while llm_inference was still in flight (head-of-line blocking regression)")
	}

	// Give the file job's terminal ack a moment to land.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(source.AckedJobs()) >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	acked := source.AckedJobs()
	if len(acked) != 1 || acked[0].ID != "file-1" {
		t.Fatalf("expected exactly file-1 to be acked while the inference job is blocked, got %v", jobIDs(acked))
	}

	fileStream := streams.get("file-1")
	if fileStream == nil || !fileStream.ended {
		t.Error("expected a terminal WriteEnd for the file job")
	}

	inferenceStream := streams.get("inference-1")
	if inferenceStream == nil || !inferenceStream.started {
		t.Error("expected the inference job's handler to have published WriteStart")
	}
	if inferenceStream != nil && inferenceStream.ended {
		t.Error("inference job should not have a terminal event yet -- its handler is still blocked")
	}

	// In-flight accounting (WorkerState, #548 self-heal / liveness) must still
	// reflect the blocked inference job even though it's on the async lane.
	if snap := state.Snapshot(); snap.InFlight < 1 {
		t.Errorf("WorkerState.InFlight = %d, want >= 1 while llm_inference is still running", snap.InFlight)
	}

	// Release the inference handler so it can finish through the normal
	// success path, and wait for it to actually be acked -- deliberately
	// BEFORE cancelling the context below, so the handler's select always
	// picks the (already-closed) release channel rather than racing it
	// against ctx.Done().
	close(release)

	deadline = time.Now().Add(2 * time.Second)
	var inferenceAcked bool
	for time.Now().Before(deadline) {
		for _, j := range source.AckedJobs() {
			if j.ID == "inference-1" {
				inferenceAcked = true
			}
		}
		if inferenceAcked {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !inferenceAcked {
		t.Fatal("inference-1 was not acked after releasing its handler")
	}

	if len(inferenceHandler.ExecutedJobs()) != 1 {
		t.Fatalf("inference handler executions = %d, want 1", len(inferenceHandler.ExecutedJobs()))
	}
	if inferenceStream := streams.get("inference-1"); inferenceStream == nil || !inferenceStream.ended {
		t.Error("expected a terminal WriteEnd for the inference job after it completed")
	}

	// ACK happens inside executeJob, before the dispatch goroutine retires its
	// in-flight ownership. Join Run before asserting that final accounting.
	// Cancel rather than wait out the full 5s timeout for clean shutdown.
	cancel()
	select {
	case <-runDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Run() did not return after the context was cancelled")
	}
	if snap := state.Snapshot(); snap.InFlight != 0 {
		t.Errorf("WorkerState.InFlight = %d, want 0 after both jobs retired", snap.InFlight)
	}
}

// TestRunnerGPUBoundAsyncLaneStillNacksUnderSlotContention pins the safety
// claim behind #903 Stage 1: putting GPU-bound jobs on the always-async lane
// removes the fetch-loop block on a maxConcurrency=1 node, but does NOT
// change what happens when a second GPU-bound job races the GPU-slot gate
// with no free slot (#825) -- it still Nacks without running the handler and
// without a terminal stream event, exactly as it already does today under
// MaxConcurrency > GPU count (TestRunnerGPUJobStillNacksUnderRealContention).
// This test is the maxConcurrency=1 analogue of that one: the async lane
// makes this contention newly REACHABLE on a maxConcurrency=1 node (before
// #903, the sole sequential slot meant a second inference job was never even
// fetched while the first ran), so it needs its own coverage that the
// reachable path still behaves like the pre-existing, accepted #825 contract
// rather than silently stranding the job. Meanwhile a concurrently-queued
// non-GPU job (FILE_READ_BYTES) must still complete normally -- the actual
// point of #903 Stage 1.
func TestRunnerGPUBoundAsyncLaneStillNacksUnderSlotContention(t *testing.T) {
	tracker := NewGPUTracker(1) // 1 GPU slot total
	if _, ok := tracker.Acquire(); !ok {
		t.Fatal("precondition: expected to acquire the tracker's only slot")
	} // now held, simulating an in-flight inference job already running elsewhere

	jobs := []*Job{
		{ID: "inference-2", Type: JobTypeLLMInference, Payload: map[string]any{}},
		{ID: "file-1", Type: JobTypeFileReadBytes, Payload: map[string]any{}},
	}
	source := NewMockJobSource("test", jobs)
	inferenceHandler := NewMockJobHandler(JobTypeLLMInference, false)
	fileHandler := NewMockJobHandler(JobTypeFileReadBytes, false)
	state := NewWorkerState()
	config := RunnerConfig{
		WorkerID:       "test-worker",
		MaxConcurrency: 1, // the #903 scenario: no semaphore pool, no slot free
		GPUTracker:     tracker,
		State:          state,
	}
	runner := NewRunner(source, []JobHandler{inferenceHandler, fileHandler}, config)

	streams := newKeyedStreamWriterFactory()
	runner.WithStreamWriterFactory(streams.factory)

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	runner.Run(ctx)

	if len(inferenceHandler.ExecutedJobs()) != 0 {
		t.Errorf("inference handler should not run when no GPU slot is available, got %d executions", len(inferenceHandler.ExecutedJobs()))
	}
	if nacked := source.NackedJobs(); len(nacked) != 1 || nacked[0].ID != "inference-2" {
		t.Errorf("Nacked jobs = %v, want exactly [inference-2]", jobIDs(nacked))
	}
	if inferenceStream := streams.get("inference-2"); inferenceStream != nil && inferenceStream.ended {
		t.Error("a GPU-slot-contention Nack must not publish a terminal event (see the #559/#825 note in runner.go)")
	}

	if len(fileHandler.ExecutedJobs()) != 1 {
		t.Errorf("file handler executions = %d, want 1 (must not be blocked by GPU-slot contention on the other job)", len(fileHandler.ExecutedJobs()))
	}
	if acked := source.AckedJobs(); len(acked) != 1 || acked[0].ID != "file-1" {
		t.Errorf("Acked jobs = %v, want exactly [file-1]", jobIDs(acked))
	}
	if fileStream := streams.get("file-1"); fileStream == nil || !fileStream.ended {
		t.Error("expected a terminal WriteEnd for the successful non-GPU job")
	}
}

// TestRunnerGPUBoundJobsSequentialWithoutTracker is the regression test for
// the nil-tracker safety gap a PR review caught in #903 Stage 1: r.gpuTracker
// is only constructed when platform.GetGPUCountSimple() finds a discrete GPU
// (cmd/work.go). Citadel explicitly supports a first-class node class with
// NO discrete GPU that still serves GPU-bound-typed inference -- CPU-only,
// native ollama, Apple Silicon (#606/#612/aceteam#6634) -- where
// r.gpuTracker is nil. On such a node, nothing else throttles concurrent
// GPU-bound dispatch: the sequential fetch loop (a GPU-bound job falling
// through to the inline `else` branch in Run()) was the ONLY thing
// serializing inference there before #903 -- accidental but real
// backpressure against a single CPU-serving engine. Unconditionally
// async-dispatching GPU-bound jobs (the initial #903 Stage 1 patch) would
// have removed that backpressure in the DEFAULT config (MaxConcurrency: 1,
// no tracker set), letting concurrently-arriving llm_inference jobs hit one
// engine with zero throttle. This test asserts the sequential fallback is
// preserved for GPU-bound jobs when no tracker is configured: a second
// llm_inference job must not even START until the first one finishes. It
// fails against the unconditional-async version of the fix.
func TestRunnerGPUBoundJobsSequentialWithoutTracker(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})

	handler := &blockingJobHandler{
		jobType: JobTypeLLMInference,
		onStart: func() { started <- struct{}{} },
		release: release,
	}

	jobs := []*Job{
		{ID: "inference-1", Type: JobTypeLLMInference, Payload: map[string]any{}},
		{ID: "inference-2", Type: JobTypeLLMInference, Payload: map[string]any{}},
	}
	source := NewMockJobSource("test", jobs)
	config := RunnerConfig{
		WorkerID:       "test-worker",
		MaxConcurrency: 1, // the default -- and GPUTracker is deliberately left nil
	}
	runner := NewRunner(source, []JobHandler{handler}, config)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	runDone := make(chan struct{})
	go func() {
		runner.Run(ctx)
		close(runDone)
	}()

	// Wait for the first job to start.
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first llm_inference job never started")
	}

	// While job 1 is still blocked in its handler, job 2 must NOT have
	// started -- on a nil-tracker node the sequential fetch loop must not
	// even fetch it yet. This is the core assertion: without the nil-tracker
	// gate, both jobs would dispatch on the always-async lane and job 2
	// would start immediately, in parallel with job 1.
	select {
	case <-started:
		t.Fatal("second llm_inference job started while the first was still in flight -- a nil-tracker node must keep GPU-bound dispatch sequential")
	case <-time.After(300 * time.Millisecond):
		// Expected: no second start yet.
	}

	if got := len(handler.ExecutedJobs()); got != 1 {
		t.Fatalf("executions while job 1 is still blocked = %d, want 1", got)
	}
	if got := len(source.AckedJobs()); got != 0 {
		t.Fatalf("acked jobs while job 1 is still blocked = %d, want 0", got)
	}

	// Release job 1 so it can complete; job 2 should then start and run to
	// completion through the same sequential path.
	close(release)

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("second llm_inference job never started after the first was released")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(source.AckedJobs()) >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	acked := source.AckedJobs()
	if len(acked) != 2 {
		t.Fatalf("acked jobs = %d, want 2 (both jobs should eventually complete sequentially)", len(acked))
	}
	if len(handler.ExecutedJobs()) != 2 {
		t.Fatalf("total executions = %d, want 2", len(handler.ExecutedJobs()))
	}

	cancel()
	select {
	case <-runDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Run() did not return after the context was cancelled")
	}
}
