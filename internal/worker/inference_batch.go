package worker

import (
	"context"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// Batched inference lanes (aceteam-ai/aceteam#16052 C1).
//
// The GPU inference lane runs one job per GPU: correct for an engine that can
// only serve one request at a time, but it leaves a continuous-batching engine
// (vLLM, llama.cpp server with parallel slots) almost idle, because the engine
// never sees a second request to batch with the first. A batched lane lets up
// to N llm_inference jobs for the same (engine, model) run concurrently, where
// N comes from the node's inference_concurrency config (or a conservative
// per-engine default).
//
// Each (engine, model) pair gets its own lane, built from the same primitive as
// the GPU inference lane, so it inherits that lane's guarantees unchanged:
//
//   - fair queuing: execution tickets are granted strictly in claim order (FIFO)
//     within a pool, and pools are independent, so a backlog for one engine or
//     model never blocks a job for another (no cross-pool head-of-line blocking);
//   - backpressure: the admission bound (3x the pool's concurrency) Nacks a job
//     for a transparent redelivery once reached, and a job that waits longer
//     than the inference queue-wait budget returns the model_warming signal the
//     platform already retries;
//   - cancellation: a job canceled while queued leaves the queue without
//     running. A started job runs to completion, exactly as before batched
//     lanes existed, so the platform still meters a billable finished turn.
//
// Job types and engines that cannot batch stay on the single-job GPU lane.
// A batched job does not take a GPUTracker slot: its concurrency bound is the
// pool's, and the engine owns how the batch shares the GPU.

// InferenceConcurrency is the operator's per-node concurrency config for
// batching engines (citadel.yaml `inference_concurrency`). Engines maps an
// engine name to its concurrent job limit; Models maps a served model id to a
// limit that overrides the engine's for jobs naming that model. A limit of 1
// (or a value below 1, which is ignored) keeps that engine or model on the
// single-job lane.
//
// The worker limit should match what the engine actually runs in parallel
// (vLLM max sequences, llama.cpp --parallel). A worker limit above the engine's
// own leaves the excess queued inside the engine, where it waits against the
// job's execution deadline instead of the lane's queue-wait budget.
type InferenceConcurrency struct {
	Engines map[string]int `yaml:"engines,omitempty" json:"engines,omitempty"`
	Models  map[string]int `yaml:"models,omitempty" json:"models,omitempty"`
}

// defaultBatchedConcurrency is the per-engine default for engines that can
// batch. Only engines listed here are eligible for a batched lane.
//
//   - vllm: continuous batching is always on, so a small fixed default is safe
//     on any card; raise it per node once the engine's max sequences and KV
//     budget are known.
//   - llamacpp / llamampere / bonsai / basalt: the server runs one request at a time unless it was
//     started with parallel slots, and Citadel does not start it with any, so
//     the default is 1 (the single-job lane). Configure the limit to match the
//     server's --parallel value.
//
// SGLang batches too, but the worker reaches it only through the text
// completions path today; it stays on the single-job lane until it has a chat
// path.
var defaultBatchedConcurrency = map[string]int{
	"vllm":       4,
	"llamacpp":   1,
	"llamampere": 1,
	"bonsai":     1,
	"basalt":     1,
}

// maxBatchedConcurrency caps any configured limit so a typo cannot open an
// effectively unbounded lane.
const maxBatchedConcurrency = 256

// batchedLaneAdmitFactor sizes a batched lane's admission depth relative to its
// concurrency, matching the GPU inference lane (admit = 3x exec).
const batchedLaneAdmitFactor = 3

// maxIdleBatchedLanes bounds how many idle (engine, model) lanes are kept for
// reuse. A job naming a model the node does not serve still gets a lane (the
// handler then answers it as unserved), so idle lanes are pruned rather than
// kept forever.
const maxIdleBatchedLanes = 8

// capacityFor resolves the concurrent job limit for (engine, model). A model
// override wins over the engine limit, which wins over the default. Engines
// without a batching default always resolve to 1.
func (c *InferenceConcurrency) capacityFor(engine, model string) int {
	def, ok := defaultBatchedConcurrency[engine]
	if !ok {
		return 1
	}
	n := def
	if c != nil {
		if v, ok := c.Engines[engine]; ok && v >= 1 {
			n = v
		}
		if v, ok := c.Models[model]; ok && v >= 1 {
			n = v
		}
	}
	if n > maxBatchedConcurrency {
		n = maxBatchedConcurrency
	}
	return n
}

// batchedInferenceTarget returns the (engine, model) a job would be served by
// when it is an llm_inference job. The engine follows the handler's own default
// (an empty backend means vllm, see parseLLMInferencePayload).
func batchedInferenceTarget(job *Job) (engine, model string, ok bool) {
	if job == nil || job.Type != JobTypeLLMInference || job.Payload == nil {
		return "", "", false
	}
	model, _ = job.Payload["model"].(string)
	model = strings.TrimSpace(model)
	if model == "" {
		return "", "", false
	}
	engine, _ = job.Payload["backend"].(string)
	engine = strings.TrimSpace(engine)
	if engine == "" {
		engine = "vllm"
	}
	return engine, model, true
}

// batchedLaneSet owns the lazily created (engine, model) lanes.
type batchedLaneSet struct {
	cfg   *InferenceConcurrency
	mu    sync.Mutex
	lanes map[string]*lane
	// gpuTotal is the node's discrete GPU count. It floors the unconfigured vllm
	// default so a node with more GPUs than the fixed default keeps the
	// one-per-GPU throughput it had before batched lanes existed.
	gpuTotal int
}

func newBatchedLaneSet(cfg *InferenceConcurrency) *batchedLaneSet {
	return &batchedLaneSet{cfg: cfg, lanes: make(map[string]*lane)}
}

// capacityFor resolves the concurrent job limit for (engine, model) on this
// node. When the operator has not configured a limit for the pair, the vllm
// default is raised to the node's GPU count: before batched lanes a vllm job ran
// on the inference lane at one per GPU, and the handler ignores the assigned GPU
// index, so an 8-GPU node served 8 concurrent requests on its single endpoint.
// An explicit engine or model limit always wins.
func (s *batchedLaneSet) capacityFor(engine, model string) int {
	n := s.cfg.capacityFor(engine, model)
	if engine == "vllm" && !s.configuredFor(engine, model) && s.gpuTotal > n {
		n = s.gpuTotal
		if n > maxBatchedConcurrency {
			n = maxBatchedConcurrency
		}
	}
	return n
}

// configuredFor reports whether the operator set an explicit positive limit for
// (engine, model), in which case the GPU-count floor does not apply.
func (s *batchedLaneSet) configuredFor(engine, model string) bool {
	if s.cfg == nil {
		return false
	}
	if v, ok := s.cfg.Engines[engine]; ok && v >= 1 {
		return true
	}
	if v, ok := s.cfg.Models[model]; ok && v >= 1 {
		return true
	}
	return false
}

// route reports whether job belongs on a batched lane: an llm_inference job for
// a batching engine whose resolved limit is above 1.
func (s *batchedLaneSet) route(job *Job) (engine, model string, ok bool) {
	if s == nil {
		return "", "", false
	}
	engine, model, ok = batchedInferenceTarget(job)
	if !ok || s.capacityFor(engine, model) <= 1 {
		return "", "", false
	}
	return engine, model, true
}

// admit finds or creates the (engine, model) lane and reserves an admission
// slot on it. Lookup, pruning and the admission reservation all happen under
// one lock, so a lane is never pruned between being found and being admitted
// to (pruning only removes lanes with nothing admitted, and admitted only grows
// under this lock). admitted=false means the lane is at its admission bound.
func (s *batchedLaneSet) admit(engine, model string) (l *lane, admitted bool) {
	key := engine + "/" + model
	s.mu.Lock()
	defer s.mu.Unlock()
	l = s.lanes[key]
	if l == nil {
		s.pruneIdleLocked()
		n := s.capacityFor(engine, model)
		l = newLane("inference-batched:"+key, n*batchedLaneAdmitFactor, n, true)
		l.batched = true
		s.lanes[key] = l
	}
	return l, l.tryAdmit()
}

// pruneIdleLocked drops idle lanes once more than maxIdleBatchedLanes exist.
// A lane is idle when nothing is admitted to it (queued or executing).
func (s *batchedLaneSet) pruneIdleLocked() {
	if len(s.lanes) < maxIdleBatchedLanes {
		return
	}
	for key, l := range s.lanes {
		if atomic.LoadInt64(&l.admitted) == 0 {
			delete(s.lanes, key)
		}
	}
}

// snapshots returns every batched lane's activity, ordered by lane name.
func (s *batchedLaneSet) snapshots() []LaneSnapshot {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	lanes := make([]*lane, 0, len(s.lanes))
	for _, l := range s.lanes {
		lanes = append(lanes, l)
	}
	s.mu.Unlock()
	sort.Slice(lanes, func(i, j int) bool { return lanes[i].name < lanes[j].name })
	out := make([]LaneSnapshot, 0, len(lanes))
	for _, l := range lanes {
		out = append(out, l.snapshot())
	}
	return out
}

// batchedSlotKey marks a context whose job holds a batched lane slot.
type batchedSlotKey struct{}

func withBatchedSlot(ctx context.Context) context.Context {
	return context.WithValue(ctx, batchedSlotKey{}, true)
}

// holdsBatchedSlot reports whether ctx belongs to a job running on a batched
// lane. Such a job skips the GPUTracker slot.
func holdsBatchedSlot(ctx context.Context) bool {
	v, _ := ctx.Value(batchedSlotKey{}).(bool)
	return v
}

// inferenceCancellable reports whether the platform's cancel flag stops this
// job mid-execution: a batched-lane job, or any llm_inference job wherever it
// runs (citadel-cli#1571), so a turn the platform cut off frees its slot
// instead of generating on.
func inferenceCancellable(ctx context.Context, job *Job) bool {
	return holdsBatchedSlot(ctx) || job.Type == JobTypeLLMInference
}
