package worker

import (
	"context"
	"fmt"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestInferenceConcurrencyCapacityFor(t *testing.T) {
	var none *InferenceConcurrency
	cfg := &InferenceConcurrency{
		Engines: map[string]int{"vllm": 16, "llamacpp": 4, "ollama": 8, "bonsai": 0},
		Models:  map[string]int{"org/big": 2, "org/huge": 10000, "org/bad": -3},
	}
	cases := []struct {
		name          string
		cfg           *InferenceConcurrency
		engine, model string
		want          int
	}{
		{"vllm default", none, "vllm", "m", 4},
		{"llamacpp default is single", none, "llamacpp", "m", 1},
		{"bonsai default is single", none, "bonsai", "m", 1},
		{"non-batching engine", none, "ollama", "m", 1},
		{"engine override", cfg, "vllm", "m", 16},
		{"llamacpp parallel slots", cfg, "llamacpp", "m", 4},
		{"model override wins", cfg, "vllm", "org/big", 2},
		{"clamped", cfg, "vllm", "org/huge", maxBatchedConcurrency},
		{"negative model value ignored", cfg, "vllm", "org/bad", 16},
		{"zero engine value ignored", cfg, "bonsai", "m", 1},
		{"config cannot make a non-batching engine batch", cfg, "ollama", "m", 1},
		{"unknown engine", cfg, "sglang", "m", 1},
	}
	for _, tc := range cases {
		if got := tc.cfg.capacityFor(tc.engine, tc.model); got != tc.want {
			t.Errorf("%s: capacityFor(%q, %q) = %d, want %d", tc.name, tc.engine, tc.model, got, tc.want)
		}
	}
}

func TestBatchedLaneRoute(t *testing.T) {
	cfg := &InferenceConcurrency{Engines: map[string]int{"llamacpp": 4}}
	set := newBatchedLaneSet(cfg)
	cases := []struct {
		name string
		job  *Job
		want string // "engine/model", "" = single-job path
	}{
		{"vllm", &Job{Type: JobTypeLLMInference, Payload: map[string]any{"backend": "vllm", "model": "m"}}, "vllm/m"},
		{"empty backend means vllm", &Job{Type: JobTypeLLMInference, Payload: map[string]any{"model": "m"}}, "vllm/m"},
		{"configured llamacpp", &Job{Type: JobTypeLLMInference, Payload: map[string]any{"backend": "llamacpp", "model": "g.gguf"}}, "llamacpp/g.gguf"},
		{"ollama stays single", &Job{Type: JobTypeLLMInference, Payload: map[string]any{"backend": "ollama", "model": "m"}}, ""},
		{"sglang stays single", &Job{Type: JobTypeLLMInference, Payload: map[string]any{"backend": "sglang", "model": "m"}}, ""},
		{"no model", &Job{Type: JobTypeLLMInference, Payload: map[string]any{"backend": "vllm"}}, ""},
		{"legacy vllm job type", &Job{Type: JobTypeVLLMInference, Payload: map[string]any{"model": "m"}}, ""},
		{"document parse", &Job{Type: JobTypeDocumentParse, Payload: map[string]any{"model": "m"}}, ""},
	}
	for _, tc := range cases {
		engine, model, ok := set.route(tc.job)
		got := ""
		if ok {
			got = engine + "/" + model
		}
		if got != tc.want {
			t.Errorf("%s: route = %q, want %q", tc.name, got, tc.want)
		}
	}
	// llama.cpp without configured parallel slots keeps the single-job path.
	if _, _, ok := newBatchedLaneSet(nil).route(&Job{Type: JobTypeLLMInference, Payload: map[string]any{"backend": "llamacpp", "model": "g.gguf"}}); ok {
		t.Error("llamacpp without configured parallel slots must stay on the single-job path")
	}
}

// gatedInferenceHandler blocks each job until its own release channel closes
// or its context ends, and records concurrency and start order.
type gatedInferenceHandler struct {
	mu       sync.Mutex
	gates    map[string]chan struct{}
	started  []string
	running  int
	maxSeen  int
	finished map[string]error
}

func newGatedInferenceHandler() *gatedInferenceHandler {
	return &gatedInferenceHandler{gates: map[string]chan struct{}{}, finished: map[string]error{}}
}

func (h *gatedInferenceHandler) CanHandle(jt string) bool { return jt == JobTypeLLMInference }

func (h *gatedInferenceHandler) gate(id string) chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	g, ok := h.gates[id]
	if !ok {
		g = make(chan struct{})
		h.gates[id] = g
	}
	return g
}

func (h *gatedInferenceHandler) release(id string) { close(h.gate(id)) }

func (h *gatedInferenceHandler) Execute(ctx context.Context, job *Job, _ StreamWriter) (*JobResult, error) {
	g := h.gate(job.ID)
	h.mu.Lock()
	h.started = append(h.started, job.ID)
	h.running++
	if h.running > h.maxSeen {
		h.maxSeen = h.running
	}
	h.mu.Unlock()
	var err error
	select {
	case <-g:
	case <-ctx.Done():
		err = ctx.Err()
	}
	h.mu.Lock()
	h.running--
	h.finished[job.ID] = err
	h.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return &JobResult{Status: JobStatusSuccess, Output: map[string]any{"content": "ok"}}, nil
}

func (h *gatedInferenceHandler) snapshot() (started []string, running, maxSeen int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.started...), h.running, h.maxSeen
}

func inferenceJob(id, backend, model string) *Job {
	return &Job{ID: id, Type: JobTypeLLMInference, Payload: map[string]any{"backend": backend, "model": model}}
}

// startBatchedRunner runs a runner with one GPU and the given concurrency
// config, and returns a stop func that releases everything and waits for Run.
func startBatchedRunner(t *testing.T, source *MockJobSource, h JobHandler, cfg *InferenceConcurrency) (*Runner, *keyedStreamWriterFactory, func()) {
	t.Helper()
	runner := NewRunner(source, []JobHandler{h}, RunnerConfig{
		WorkerID:             "test-worker",
		NodeID:               "42",
		MaxConcurrency:       1,
		GPUTracker:           NewGPUTracker(1),
		ActivityFn:           func(string, string) {},
		InferenceConcurrency: cfg,
	})
	streams := newKeyedStreamWriterFactory()
	runner.WithStreamWriterFactory(streams.factory)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	done := make(chan struct{})
	go func() { runner.Run(ctx); close(done) }()
	return runner, streams, func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("Run did not return after cancel")
		}
	}
}

func ackedIDs(s *MockJobSource) map[string]bool {
	out := map[string]bool{}
	for _, j := range s.AckedJobs() {
		out[j.ID] = true
	}
	return out
}

// TestRunnerBatchedLaneHonorsConcurrencyLimit: a one-GPU node with vllm
// configured for 3 runs exactly 3 jobs at once (not 1 per GPU, not more than
// 3), queues the rest without Nacking, and drains them all.
func TestRunnerBatchedLaneHonorsConcurrencyLimit(t *testing.T) {
	h := newGatedInferenceHandler()
	var jobs []*Job
	for i := 1; i <= 7; i++ {
		jobs = append(jobs, inferenceJob(fmt.Sprintf("j%d", i), "vllm", "m"))
	}
	source := NewMockJobSource("test", jobs)
	runner, _, stop := startBatchedRunner(t, source, h, &InferenceConcurrency{Engines: map[string]int{"vllm": 3}})
	defer stop()

	if !laneWaitFor(5*time.Second, func() bool { _, running, _ := h.snapshot(); return running == 3 }) {
		started, running, _ := h.snapshot()
		t.Fatalf("expected 3 concurrent jobs, running=%d started=%v", running, started)
	}
	// Give the runner time to (wrongly) start a 4th.
	time.Sleep(100 * time.Millisecond)
	if _, running, maxSeen := h.snapshot(); running != 3 || maxSeen != 3 {
		t.Fatalf("running=%d maxSeen=%d, want 3/3", running, maxSeen)
	}
	if !laneWaitFor(5*time.Second, func() bool {
		snaps := runner.batchedLanes.snapshots()
		return len(snaps) == 1 && snaps[0].Executing == 3 && snaps[0].Queued == 4 && snaps[0].ExecCapacity == 3
	}) {
		t.Fatalf("lane snapshot = %+v, want executing 3, queued 4, capacity 3", runner.batchedLanes.snapshots())
	}
	if n := len(source.NackedJobs()); n != 0 {
		t.Fatalf("no job may be Nacked under the admission bound, nacked=%v", jobIDs(source.NackedJobs()))
	}
	for i := 1; i <= 7; i++ {
		h.release(fmt.Sprintf("j%d", i))
	}
	if !laneWaitFor(5*time.Second, func() bool { return len(source.AckedJobs()) == 7 }) {
		t.Fatalf("expected all 7 jobs acked, acked=%v", jobIDs(source.AckedJobs()))
	}
	if _, _, maxSeen := h.snapshot(); maxSeen != 3 {
		t.Fatalf("maxSeen=%d, want 3", maxSeen)
	}
}

// TestRunnerBatchedLaneAdmissionBoundNacks: past 3x the concurrency the lane
// Nacks for a transparent redelivery instead of claiming unbounded work.
func TestRunnerBatchedLaneAdmissionBoundNacks(t *testing.T) {
	h := newGatedInferenceHandler()
	var jobs []*Job
	for i := 1; i <= 8; i++ {
		jobs = append(jobs, inferenceJob(fmt.Sprintf("j%d", i), "vllm", "m"))
	}
	source := NewMockJobSource("test", jobs)
	_, _, stop := startBatchedRunner(t, source, h, &InferenceConcurrency{Engines: map[string]int{"vllm": 2}})
	defer stop()

	// Admission depth = 2*3 = 6: j7 and j8 must be Nacked, never run.
	if !laneWaitFor(5*time.Second, func() bool { return len(source.NackedJobs()) == 2 }) {
		t.Fatalf("expected 2 Nacks at the admission bound, nacked=%v", jobIDs(source.NackedJobs()))
	}
	for _, j := range source.NackedJobs() {
		if j.ID != "j7" && j.ID != "j8" {
			t.Fatalf("unexpected Nack for %s", j.ID)
		}
	}
	for i := 1; i <= 8; i++ {
		h.release(fmt.Sprintf("j%d", i))
	}
	if !laneWaitFor(5*time.Second, func() bool { return len(source.AckedJobs()) == 6 }) {
		t.Fatalf("expected the 6 admitted jobs acked, acked=%v", jobIDs(source.AckedJobs()))
	}
}

// TestRunnerBatchedLaneQueueFairness: queued jobs get slots strictly in claim
// order, and a backlog on one (engine, model) pool never blocks another pool.
func TestRunnerBatchedLaneQueueFairness(t *testing.T) {
	h := newGatedInferenceHandler()
	jobs := []*Job{
		inferenceJob("a1", "vllm", "model-a"),
		inferenceJob("a2", "vllm", "model-a"),
		inferenceJob("a3", "vllm", "model-a"),
		inferenceJob("a4", "vllm", "model-a"),
		inferenceJob("a5", "vllm", "model-a"),
		inferenceJob("b1", "vllm", "model-b"),
	}
	source := NewMockJobSource("test", jobs)
	_, _, stop := startBatchedRunner(t, source, h, &InferenceConcurrency{Engines: map[string]int{"vllm": 2}})
	defer stop()

	// Pool a is saturated with a3..a5 queued; b1 is claimed after them and must
	// still start right away on its own pool.
	if !laneWaitFor(5*time.Second, func() bool {
		started, _, _ := h.snapshot()
		return len(started) == 3
	}) {
		started, _, _ := h.snapshot()
		t.Fatalf("expected a1, a2 and b1 running, started=%v", started)
	}
	started, _, _ := h.snapshot()
	got := map[string]bool{}
	for _, id := range started {
		got[id] = true
	}
	if !got["a1"] || !got["a2"] || !got["b1"] {
		t.Fatalf("started=%v, want a1, a2 and b1 (a backlog on model-a must not block model-b)", started)
	}

	// Free one slot at a time: the next job to start is always the oldest queued.
	for i, next := range []string{"a3", "a4", "a5"} {
		h.release(fmt.Sprintf("a%d", i+1))
		want := 4 + i
		if !laneWaitFor(5*time.Second, func() bool {
			s, _, _ := h.snapshot()
			return len(s) == want
		}) {
			s, _, _ := h.snapshot()
			t.Fatalf("after releasing a%d expected %s to start, started=%v", i+1, next, s)
		}
		time.Sleep(30 * time.Millisecond)
		s, _, _ := h.snapshot()
		if len(s) != want || s[want-1] != next {
			t.Fatalf("after releasing a%d started=%v, want %s next and nothing else", i+1, s, next)
		}
	}
	for _, id := range []string{"a4", "a5", "b1"} {
		h.release(id)
	}
	if !laneWaitFor(5*time.Second, func() bool { return len(source.AckedJobs()) == 6 }) {
		t.Fatalf("expected all jobs acked, acked=%v", jobIDs(source.AckedJobs()))
	}
}

// TestRunnerBatchedLaneCancelMidGenerationRunsToCompletion: a batched job whose
// platform cancel flag is set while it generates keeps running. The lane has no
// mid-generation watch, so a started turn finishes and stays billable, exactly as
// before batched lanes existed. The flag is still honored before the handler runs.
func TestRunnerBatchedLaneCancelMidGenerationRunsToCompletion(t *testing.T) {
	h := newGatedInferenceHandler()
	jobs := []*Job{
		inferenceJob("j1", "vllm", "m"),
		inferenceJob("j2", "vllm", "m"),
		inferenceJob("j3", "vllm", "m"),
	}
	source := NewMockJobSource("test", jobs)
	_, streams, stop := startBatchedRunner(t, source, h, &InferenceConcurrency{Engines: map[string]int{"vllm": 2}})
	defer stop()

	if !laneWaitFor(5*time.Second, func() bool { _, running, _ := h.snapshot(); return running == 2 }) {
		t.Fatal("expected j1 and j2 running")
	}
	source.SetCancelled("j1")
	// Give a mid-generation poller ample time to (wrongly) interrupt j1.
	time.Sleep(150 * time.Millisecond)
	h.mu.Lock()
	j1Err := h.finished["j1"]
	running := h.running
	h.mu.Unlock()
	if j1Err != nil {
		t.Fatalf("j1 must not be interrupted mid-generation, handler returned %v", j1Err)
	}
	if running != 2 {
		t.Fatalf("j1 must keep running after a mid-generation cancel flag, running=%d", running)
	}
	if s := streams.get("j1"); s == nil || s.cancelled {
		t.Fatalf("j1 must not publish a cancelled terminal: %+v", s)
	}

	h.release("j1")
	h.release("j2")
	if !laneWaitFor(5*time.Second, func() bool {
		s, _, _ := h.snapshot()
		return len(s) == 3 && s[2] == "j3"
	}) {
		s, _, _ := h.snapshot()
		t.Fatalf("j3 did not get the slot released by j1, started=%v", s)
	}
	h.release("j3")
	if !laneWaitFor(5*time.Second, func() bool { return len(source.AckedJobs()) == 3 }) {
		t.Fatalf("expected all jobs acked, acked=%v", jobIDs(source.AckedJobs()))
	}
	if s := streams.get("j1"); s == nil || !s.ended || s.cancelled || s.endResult["content"] != "ok" {
		t.Fatalf("j1 must finish with a success end event, got %+v", s)
	}
}

// TestRunnerBatchedLaneEngineDown: with the engine not listening, every batched
// job is answered promptly through the real handler (an untargeted job is
// released for another node, a node-targeted job gets a terminal error) and no
// slot is left held.
func TestRunnerBatchedLaneEngineDown(t *testing.T) {
	srv := httptest.NewServer(nil)
	downURL := srv.URL
	srv.Close() // nothing listens on this port now

	h := NewLLMInferenceHandler().WithOnlyBackends(map[string]string{"vllm": downURL})
	var jobs []*Job
	for i := 1; i <= 6; i++ {
		payload := map[string]any{
			"backend":  "vllm",
			"model":    "m",
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		}
		if i > 3 {
			payload["target_node"] = "42"
		}
		jobs = append(jobs, &Job{ID: fmt.Sprintf("j%d", i), Type: JobTypeLLMInference, Payload: payload})
	}
	source := NewMockJobSource("test", jobs)
	runner, streams, stop := startBatchedRunner(t, source, h, &InferenceConcurrency{Engines: map[string]int{"vllm": 2}})
	defer stop()

	answered := func() int {
		return len(source.AckedJobs()) + len(source.FailedJobs()) + len(source.NackedJobs())
	}
	if !laneWaitFor(10*time.Second, func() bool { return answered() == 6 }) {
		t.Fatalf("jobs were not answered with the engine down: acked=%v failed=%v nacked=%v",
			jobIDs(source.AckedJobs()), jobIDs(source.FailedJobs()), jobIDs(source.NackedJobs()))
	}
	nacked := map[string]bool{}
	for _, j := range source.NackedJobs() {
		nacked[j.ID] = true
	}
	for i := 1; i <= 6; i++ {
		id := fmt.Sprintf("j%d", i)
		if i <= 3 {
			if !nacked[id] {
				t.Errorf("%s: an untargeted job must be released for another node", id)
			}
			continue
		}
		s := streams.get(id)
		if s == nil || !s.errored {
			t.Errorf("%s: expected a terminal engine-unavailable error, got %+v", id, s)
		}
	}
	if !laneWaitFor(5*time.Second, func() bool {
		for _, s := range runner.batchedLanes.snapshots() {
			if s.Executing != 0 || s.Queued != 0 {
				return false
			}
		}
		return true
	}) {
		t.Fatalf("slots still held after engine-down answers: %+v", runner.batchedLanes.snapshots())
	}
}

// TestRunnerSingleJobLaneUnchangedForNonBatchingEngine: an engine that cannot
// batch keeps one job per GPU.
func TestRunnerSingleJobLaneUnchangedForNonBatchingEngine(t *testing.T) {
	h := newGatedInferenceHandler()
	jobs := []*Job{
		inferenceJob("o1", "ollama", "m"),
		inferenceJob("o2", "ollama", "m"),
	}
	source := NewMockJobSource("test", jobs)
	runner, _, stop := startBatchedRunner(t, source, h, &InferenceConcurrency{Engines: map[string]int{"vllm": 8}})
	defer stop()

	if !laneWaitFor(5*time.Second, func() bool { _, running, _ := h.snapshot(); return running == 1 }) {
		t.Fatal("expected one ollama job running")
	}
	time.Sleep(100 * time.Millisecond)
	if _, running, maxSeen := h.snapshot(); running != 1 || maxSeen != 1 {
		t.Fatalf("running=%d maxSeen=%d, want 1/1 on the single-job lane", running, maxSeen)
	}
	if snaps := runner.batchedLanes.snapshots(); len(snaps) != 0 {
		t.Fatalf("no batched lane expected for a non-batching engine, got %+v", snaps)
	}
	h.release("o1")
	h.release("o2")
	if !laneWaitFor(5*time.Second, func() bool { return len(source.AckedJobs()) == 2 }) {
		t.Fatalf("expected both jobs acked, acked=%v", jobIDs(source.AckedJobs()))
	}
}

// TestBatchedLaneSetGPUFloor: with no explicit inference_concurrency limit, the
// vllm default is raised to the node's GPU count so a node with more than 4 GPUs
// keeps the one-per-GPU throughput it had before batched lanes existed. An
// explicit limit always wins, and the GPU count never lowers the default.
func TestBatchedLaneSetGPUFloor(t *testing.T) {
	cases := []struct {
		name     string
		cfg      *InferenceConcurrency
		gpuTotal int
		engine   string
		model    string
		want     int
	}{
		{"no config, 8 GPUs", nil, 8, "vllm", "m", 8},
		{"no config, 2 GPUs keeps default", nil, 2, "vllm", "m", 4},
		{"no config, 0 GPUs keeps default", nil, 0, "vllm", "m", 4},
		{"explicit engine limit wins over GPU floor", &InferenceConcurrency{Engines: map[string]int{"vllm": 2}}, 8, "vllm", "m", 2},
		{"explicit model limit wins over GPU floor", &InferenceConcurrency{Models: map[string]int{"m": 3}}, 8, "vllm", "m", 3},
		{"unrelated engine config does not block the floor", &InferenceConcurrency{Engines: map[string]int{"llamacpp": 4}}, 8, "vllm", "m", 8},
		{"other engines are not floored", nil, 8, "ollama", "m", 1},
	}
	for _, tc := range cases {
		set := newBatchedLaneSet(tc.cfg)
		set.gpuTotal = tc.gpuTotal
		if got := set.capacityFor(tc.engine, tc.model); got != tc.want {
			t.Errorf("%s: capacityFor(%q, %q) = %d, want %d", tc.name, tc.engine, tc.model, got, tc.want)
		}
	}
}

func TestBatchedLaneSetPrunesIdleLanes(t *testing.T) {
	set := newBatchedLaneSet(nil)
	for i := 0; i < maxIdleBatchedLanes; i++ {
		l, ok := set.admit("vllm", fmt.Sprintf("m%d", i))
		if !ok {
			t.Fatal("admit failed")
		}
		l.releaseAdmit()
	}
	busy, ok := set.admit("vllm", "busy")
	if !ok {
		t.Fatal("admit failed")
	}
	defer busy.releaseAdmit()
	if n := len(set.snapshots()); n != 1 {
		t.Fatalf("idle lanes must be pruned once the set is full, have %d lanes", n)
	}
	if _, ok := set.admit("vllm", "other"); !ok {
		t.Fatal("admit failed")
	}
	if n := len(set.snapshots()); n != 2 {
		t.Fatalf("a busy lane must never be pruned, have %d lanes", n)
	}
}

// TestRunnerBatchedLaneQueueWaitReturnsWarming: a job that cannot get a batched
// slot within the queue-wait budget answers with the model_warming signal the
// platform retries, never a silent Nack, and never reaches the handler.
func TestRunnerBatchedLaneQueueWaitReturnsWarming(t *testing.T) {
	h := newGatedInferenceHandler()
	jobs := []*Job{
		inferenceJob("j1", "vllm", "m"),
		inferenceJob("j2", "vllm", "m"),
		inferenceJob("j3", "vllm", "m"),
	}
	source := NewMockJobSource("test", jobs)
	runner := NewRunner(source, []JobHandler{h}, RunnerConfig{
		WorkerID:             "test-worker",
		MaxConcurrency:       1,
		GPUTracker:           NewGPUTracker(1),
		ActivityFn:           func(string, string) {},
		InferenceConcurrency: &InferenceConcurrency{Engines: map[string]int{"vllm": 2}},
	})
	runner.inferenceQueueWait = 60 * time.Millisecond
	streams := newKeyedStreamWriterFactory()
	runner.WithStreamWriterFactory(streams.factory)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { runner.Run(ctx); close(done) }()

	if !laneWaitFor(5*time.Second, func() bool { return ackedIDs(source)["j3"] }) {
		t.Fatalf("j3 must be answered with model_warming, acked=%v nacked=%v", jobIDs(source.AckedJobs()), jobIDs(source.NackedJobs()))
	}
	if s := streams.get("j3"); s == nil || !s.ended || s.endResult["status"] != "model_warming" {
		t.Fatalf("j3: expected a model_warming end event, got %+v", s)
	}
	if started, _, _ := h.snapshot(); len(started) != 2 {
		t.Fatalf("only j1 and j2 may reach the handler, started=%v", started)
	}
	h.release("j1")
	h.release("j2")
	if !laneWaitFor(5*time.Second, func() bool { return len(source.AckedJobs()) == 3 }) {
		t.Fatalf("expected all jobs acked, acked=%v", jobIDs(source.AckedJobs()))
	}
	cancel()
	<-done
}
