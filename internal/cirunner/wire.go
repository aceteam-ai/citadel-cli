package cirunner

import (
	"encoding/json"
	"time"
)

// Secret holds a JIT runner config. Every rendering of it (fmt verbs, JSON,
// Go syntax) is redacted, so logging a struct that carries one cannot leak it.
// Reveal is the only way to read the value and has exactly two callers: the
// handoff encoder and the slot stdin writer.
type Secret struct{ v string }

// NewSecret wraps a JIT config value.
func NewSecret(v string) Secret { return Secret{v: v} }

// Reveal returns the raw value.
func (s Secret) Reveal() string { return s.v }

// Empty reports whether no value is held.
func (s Secret) Empty() bool { return s.v == "" }

func (s Secret) String() string   { return "[redacted]" }
func (s Secret) GoString() string { return "[redacted]" }

// MarshalJSON never emits the value.
func (s Secret) MarshalJSON() ([]byte, error) { return []byte(`"[redacted]"`), nil }

// Handoff operations. One request and one response per connection.
const (
	OpStatus    = "status"
	OpArm       = "arm"
	OpRetire    = "retire"
	OpRetireAll = "retire_all"
)

// Slot states reported by the supervisor.
const (
	SlotStarting = "starting"
	SlotIdle     = "idle"
	SlotBusy     = "busy"
	SlotDraining = "draining"
)

// SlotKindWarm is the S1 slot kind: an idle registered runner kept ready and
// re-armed after each job. Demand-driven slots are a later slice.
const SlotKindWarm = "warm"

// ArmRequest asks the supervisor to start one slot with a JIT config.
type ArmRequest struct {
	SlotID     string   `json:"slot_id"`
	Image      string   `json:"image"`
	VCPU       int      `json:"vcpu"`
	MemoryMB   int      `json:"memory_mb"`
	PidsLimit  int      `json:"pids_limit"`
	RunnerID   int64    `json:"runner_id,omitempty"`
	RunnerName string   `json:"runner_name"`
	Labels     []string `json:"labels,omitempty"`
	PolicyHash string   `json:"policy_hash,omitempty"`
	JITConfig  Secret   `json:"-"`
}

// Request is the worker-to-supervisor message.
type Request struct {
	Op                   string      `json:"op"`
	Arm                  *ArmRequest `json:"arm,omitempty"`
	SlotID               string      `json:"slot_id,omitempty"`
	SinceSeq             uint64      `json:"since_seq,omitempty"`
	DrainDeadlineSeconds int         `json:"drain_deadline_seconds,omitempty"`
}

// wireRequest is the encoded form. It is the only place the JIT config is
// serialized, and only onto the handoff socket.
type wireRequest struct {
	Request
	JITConfig string `json:"jit_config,omitempty"`
}

func encodeRequest(r Request) ([]byte, error) {
	w := wireRequest{Request: r}
	if r.Arm != nil {
		w.JITConfig = r.Arm.JITConfig.Reveal()
	}
	return json.Marshal(w)
}

func decodeRequest(b []byte) (Request, error) {
	var w wireRequest
	if err := json.Unmarshal(b, &w); err != nil {
		return Request{}, err
	}
	r := w.Request
	if r.Arm != nil {
		r.Arm.JITConfig = NewSecret(w.JITConfig)
	}
	return r, nil
}

// SlotStatus is one slot as the supervisor sees it.
type SlotStatus struct {
	ID         string     `json:"id"`
	State      string     `json:"state"`
	Kind       string     `json:"kind"`
	RunnerID   int64      `json:"runner_id,omitempty"`
	RunnerName string     `json:"runner_name"`
	Labels     []string   `json:"labels,omitempty"`
	VCPU       int        `json:"vcpu"`
	MemoryMB   int        `json:"memory_mb"`
	PolicyHash string     `json:"policy_hash,omitempty"`
	ArmedAt    time.Time  `json:"armed_at"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	JobName    string     `json:"job_name,omitempty"`
}

// Job conclusions. Success, failure and cancelled come from the runner's own
// "completed with result" line; runner_lost means the slot ended after a job
// started but before the runner reported a result (killed, drained past the
// deadline, crashed).
const (
	ConclusionSuccess   = "success"
	ConclusionFailure   = "failure"
	ConclusionCancelled = "cancelled"
	ConclusionLost      = "runner_lost"
)

// JobFacts is the per-job record a savings ledger consumes (aceteam#17006).
// Field names are a stable contract: add fields, never rename or retype one.
// Fields the runner did not expose are omitted, never guessed.
type JobFacts struct {
	// Seq is a per-supervisor sequence number, for incremental reads.
	Seq uint64 `json:"seq"`
	// RunnerID and RunnerName identify the single-use JIT registration. One
	// registration runs at most one job, so runner_name (or runner_id) is the
	// dedupe and join key against the GitHub jobs API.
	RunnerID   int64  `json:"runner_id,omitempty"`
	RunnerName string `json:"runner_name"`
	// Repo, WorkflowRunID, RunAttempt and Job come from the runner's job
	// started hook (GITHUB_REPOSITORY, GITHUB_RUN_ID, GITHUB_RUN_ATTEMPT,
	// GITHUB_JOB). They are job-reported values.
	Repo          string `json:"repo,omitempty"`
	WorkflowRunID int64  `json:"workflow_run_id,omitempty"`
	RunAttempt    int    `json:"run_attempt,omitempty"`
	Job           string `json:"job,omitempty"`
	// JobID is the numeric workflow job id. The runner does not expose it to
	// the node, so it is omitted today; the ledger resolves it by runner_name.
	JobID int64 `json:"job_id,omitempty"`
	// JobName is the display name the runner printed when the job started.
	JobName string `json:"job_name,omitempty"`
	// Labels are the runner labels the broker registered the slot with.
	Labels []string `json:"labels,omitempty"`
	// OS and Arch are the slot platform in the runner's vocabulary
	// (Linux, X64 / ARM64).
	OS   string `json:"os"`
	Arch string `json:"arch"`
	// SlotVCPU and SlotMemoryMB are the slot container's cgroup limits.
	SlotVCPU     int    `json:"slot_vcpu"`
	SlotMemoryMB int    `json:"slot_memory_mb"`
	SlotKind     string `json:"slot_kind"`
	// StartedAt is when the runner reported the job running; FinishedAt is
	// when the job result was reported or the slot ended.
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	// Conclusion is one of success, failure, cancelled, runner_lost.
	Conclusion string `json:"conclusion"`
}

// SlotFailure records a slot that ended before it took a job without being
// retired (a bad image, a failed pull, a refused registration). The worker
// backs off and releases the unused registration.
type SlotFailure struct {
	Seq      uint64    `json:"seq"`
	SlotID   string    `json:"slot_id"`
	RunnerID int64     `json:"runner_id,omitempty"`
	At       time.Time `json:"at"`
}

// SupervisorStatus is the supervisor's answer to every request.
type SupervisorStatus struct {
	Ready          bool          `json:"ready"`
	NotReadyReason string        `json:"not_ready_reason,omitempty"`
	MaxSlots       int           `json:"max_slots"`
	SlotsRoot      string        `json:"slots_root"`
	Slots          []SlotStatus  `json:"slots"`
	Jobs           []JobFacts    `json:"jobs,omitempty"`
	Failures       []SlotFailure `json:"failures,omitempty"`
	LastSeq        uint64        `json:"last_seq"`
}

// Response is the supervisor-to-worker message.
type Response struct {
	OK     bool              `json:"ok"`
	Error  string            `json:"error,omitempty"`
	Status *SupervisorStatus `json:"status,omitempty"`
}

func encodeResponse(r Response) ([]byte, error) { return json.Marshal(r) }

func decodeResponse(b []byte) (Response, error) {
	var r Response
	err := json.Unmarshal(b, &r)
	return r, err
}
