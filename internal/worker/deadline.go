package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/meetingpolicy"
)

// Fallback per-job execution budgets (issue #548). PR #552 added an OPT-IN
// per-job timeout carried in the payload (timeout_ms). But the wedge that
// motivated #548 -- a meeting/transcribe handler stuck in a permission-denied
// retry loop that silently blocked the whole sequential consume loop for 4+
// hours -- happened precisely BECAUSE no backend budget was present: with no
// timeout_ms the handler ran synchronously and unbounded. So the worker now
// applies a GENEROUS default deadline even when the backend sends none, chosen
// per job-type so a legitimately long job (a huge model pull, a long recording)
// is never killed while a genuinely wedged handler is bounded and abandoned.
//
// Precedence: an explicit payload timeout_ms always wins; otherwise the default
// for the job's class applies; a class configured to 0 seconds is unbounded.
const (
	// defaultJobTimeoutSeconds bounds ordinary jobs (inference, shell, file ops,
	// VNC, transcribe, ...). 60min comfortably exceeds every legitimate case --
	// e.g. a single CPU whisper transcription self-bounds at ~32min -- so a job
	// that blows past it is wedged, not merely slow.
	defaultJobTimeoutSeconds = 3600
	// defaultLongJobTimeoutSeconds bounds long-SESSION jobs whose real-world
	// duration is naturally large but finite (a recorded meeting, an
	// interactive co-browse). 4h catches a wedge while not killing a real
	// long meeting.
	defaultLongJobTimeoutSeconds = 14400
)

// jobTimeoutDefaultEnvVar / jobTimeoutLongEnvVar tune the two fallback tiers.
// Following the SERVICE_* env convention already used in the repo. Set either to
// 0 to make that tier unbounded (restore the pre-#548 no-cap behavior).
const (
	jobTimeoutDefaultEnvVar = "WORKER_JOB_TIMEOUT_SECONDS"
	jobTimeoutLongEnvVar    = "WORKER_JOB_TIMEOUT_LONG_SECONDS"
)

// longSessionJobTypes get the generous long-tier fallback. These legitimately
// run for the length of a human session but are still bounded in the real world.
//
// JobTypeTranscribeAudio is here (citadel#1045) because a caller-selected larger
// model (medium/large-v3, int8 on CPU) transcribing a long recording runs
// several-x slower than real time — a ~38-minute clip at medium can take a few
// hours — which the default 60-minute tier would abandon mid-transcription (the
// exact case #1045 exists to make work). 4h is under the 5h self-heal STUCK
// ceiling.
//
// Because TRANSCRIBE_AUDIO is NOT in gpuBoundJobTypes (deliberately excluded —
// the faster-whisper sidecar does not share the GPU-serving path the tracker
// models), it never took the inference lane, so membership HERE routes it onto
// the #489 always-async goroutine on EVERY node (GPU and CPU alike), changing it
// from the prior inline (maxConcurrency=1) / semaphore-pool (maxConcurrency>1)
// dispatch. That is SAFE — the async lane is the identical claim/execute path
// (same per-job watchdog, terminal events, cancellation, in-flight accounting;
// only the concurrency gate is bypassed) — and DESIRABLE: a multi-hour
// transcription no longer blocks the fetch loop inline (the #489 head-of-line
// rationale, now applied to transcribe too). The one real consequence: the prior
// inline serialization of concurrent TRANSCRIBE_AUDIO on a maxConcurrency=1 node
// is removed, so two can now run at once. That is bounded downstream by the
// whisper sidecar's single-slot _model_lock (services/whisper-service/app.py):
// two concurrent transcribes requesting DIFFERENT model_sizes evict+reload each
// other (thrash) rather than corrupt anything — accepted for v1. The in-process
// meeting transcribe rides MEETING_JOIN's own long tier and is unaffected.
var longSessionJobTypes = map[string]struct{}{
	JobTypeMeetingJoin:     {},
	JobTypeHuddleJoin:      {},
	JobTypeCobrowse:        {},
	JobTypeTranscribeAudio: {},
}

// unboundedJobTypes get NO fallback deadline: their duration is dominated by
// external factors (download size / build time / VM clone) with opaque progress,
// so any blanket cap risks killing a legitimate job. They are still bounded when
// the backend sends an explicit timeout_ms, and the self-heal monitor (#548) is
// the backstop if one of these ever truly wedges.
var unboundedJobTypes = map[string]struct{}{
	JobTypeDownloadModel:     {},
	JobTypeOllamaPull:        {},
	JobTypeModelCachePull:    {},
	JobTypeFineTuneStart:     {},
	JobTypeServiceStart:      {},
	JobTypeIOSBuild:          {},
	JobTypeAndroidBuild:      {},
	JobTypeGomobileBuild:     {},
	JobTypeInstanceProvision: {},
	JobTypeAgentUpdate:       {},
	JobTypeWhatsAppProvision: {},
	// APP_DEPLOY pulls an image and creates a pod inline, with opaque duration
	// (pull size), so it gets no fallback deadline (CRAM A1, aceteam#9672).
	// Unbounded membership ALSO routes it onto the serialized (exec-1) lane via
	// serializedLaneJobTypes' superset, which is what makes host-port allocation
	// race-free without a lock (services.AllocateAppPodPort). The other APP_*
	// verbs (stop/start/status/logs/destroy) are quick and take the default tier.
	JobTypeAppDeploy: {},
}

// serializedLaneJobTypes decides which job types are routed onto the general
// UNBOUNDED EXECUTION LANE (runner.go, exec-concurrency 1) -- a SEPARATE concern
// from unboundedJobTypes above, which decides the per-job WATCHDOG TIER. It is
// the set of job types that read-modify-write the whole citadel.yaml
// (addServiceToManifestFile / setDesiredStatusInManifestFile /
// setEvictedMarkersInManifestFile, internal/jobs/service_handler.go) or
// modules.lock (UpsertLockEntry / DeleteLockEntry, internal/catalog/lockfile.go)
// with NO file lock -- so running two of them concurrently is a whole-file
// read-modify-write race (citadel-cli#908 §1b/§2c). Routing them to a lane with
// exec-concurrency 1 preserves EXACTLY today's implicit single-writer guarantee
// (the sequential fetch loop was that lock) while decoupling claim from execute.
//
// It is a SUPERSET of unboundedJobTypes: every unbounded job is a manifest
// writer or a long opaque job that today ran one-at-a-time on the sequential
// loop, PLUS the manifest/lockfile writers that are NOT unbounded --
// MODULE_SET (drives cmd/module_ops.go's Install/Uninstall, writing both files),
// SERVICE_STOP (setDesiredStatusInManifestFile), and APPLY_DEVICE_CONFIG
// (ConfigHandler.updateManifest, internal/jobs/config_handler.go: a full
// ReadFile -> yaml.Unmarshal -> mutate -> yaml.Marshal -> non-atomic
// os.WriteFile of citadel.yaml). Keeping these OUT of unboundedJobTypes is
// deliberate: they keep their generous default watchdog deadline (they are not
// opaque unbounded work), they only join the serialized EXECUTION lane.
//
// APPLY_DEVICE_CONFIG is the sharp one: it is neither gpu-bound nor
// long-session, so without this membership it fell to the INLINE default branch
// and could truncate-write citadel.yaml CONCURRENTLY with a serialized-lane
// manifest writer (SERVICE_START/SERVICE_STOP/MODULE_SET) executing on the
// exec-cap-1 lane goroutine -- a torn read / lost update on a live node. The
// exec-cap-1 lane reproduces single-writer safety only for jobs ON the lane, so
// every manifest writer must be on it. Membership is pinned by
// TestSerializedLaneJobTypes; extend THIS set (not the routing check in
// runner.go) when a new manifest/lockfile writer is added, mirroring the
// needsGPUSlot/gpuBoundJobTypes precedent.
//
// MODEL_CACHE_EVICT joins the same way, for the identical reason applied to a
// DIFFERENT shared file (citadel-cli#682 P2a, docs/design-cache-ownership.md
// §8.2): it is not itself a citadel.yaml/modules.lock writer, but it now
// mutates internal/cacheindex's cache-index.json (jobs.CacheIndexStore) via a
// read-modify-write with no file lock of its own -- the SAME shape as the
// manifest writers above. Before this it ran on the INLINE default branch and
// could execute CONCURRENTLY with MODEL_CACHE_PULL (already unbounded, and
// therefore already on this lane): a pull's own before/after-size no-op
// detection (llamaCppPullSucceeded's doc comment, internal/jobs/
// model_cache_pull.go) already flagged a concurrent eviction mid-pull as a
// pre-existing accounting hazard, and an os.RemoveAll racing an in-progress
// `hf download` into the SAME hub directory is worse than an accounting bug.
// Routing it here makes the cache index a clean single-writer, closing both.
var serializedLaneJobTypes = func() map[string]struct{} {
	m := map[string]struct{}{
		JobTypeModuleSet:         {},
		JobTypeFineTuneStart:     {},
		JobTypeServiceStop:       {},
		JobTypeApplyDeviceConfig: {},
		JobTypeModelCacheEvict:   {},
		// Template runs keep the serialized exec-1 lane so retries cannot race
		// over their per-job workspace, but unlike opaque model pulls/builds they
		// use the generous long-tier watchdog fallback below.
		JobTypeRunJobTemplate: {},
	}
	for jt := range unboundedJobTypes {
		m[jt] = struct{}{}
	}
	return m
}()

// needsSerializedLane reports whether jobType executes on the general unbounded
// (exec-concurrency-1) lane. See serializedLaneJobTypes.
func needsSerializedLane(jobType string) bool {
	_, ok := serializedLaneJobTypes[jobType]
	return ok
}

// The dedicated HEAVY execution lane (exec 1, admit 2 — runner.go) and the
// cooperative mid-job cancel WATCH used to be runner-side type allowlists that
// each held only FILE_INDEX. They are now HANDLER-DECLARED capabilities
// (jobs.JobCapabilities, resolved via Runner.capabilitiesFor, citadel-cli#1287):
//
//   - Lane == LaneHeavy routes onto the dedicated heavy lane: a single DISPATCHED
//     long writer off the fetch loop (exec 1 gives single-writer safety with no
//     new lock), isolated from the serialized manifest-writer lane so a multi-hour
//     index never queues a deploy. admit 2 lets a second heavy job be claimed and
//     queued while exec 1 keeps only one executing.
//   - CooperativeCancel requests the graceful watch that polls job:cancelled:<id>
//     and sets JobContext.CancelRequested at a safe unit boundary (as opposed to
//     HUDDLE_JOIN's hard ctx-cancel watch), so FILE_INDEX commits the current file
//     then returns `cancelled` with partial counts.
//
// FILE_INDEX declares both (jobs.FileIndexHandler.Capabilities). Lane membership
// and the watchdog TIER are SEPARATE decisions: a heavy job declares DeadlineLong
// but is NOT in longSessionJobTypes (that set also means the #489 always-async
// goroutine, which would race this lane's dispatch). Pinned by
// TestHeavyLaneJobTypes / TestCooperativeCancelJobTypes.

// resolveJobTimeout returns the execution budget the runner should apply to a
// job. An explicit payload timeout_ms wins; otherwise the per-class fallback
// applies. ok=false means "run unbounded" (no watchdog), preserving the exact
// prior behavior for that path.
func (r *Runner) resolveJobTimeout(job *Job) (time.Duration, bool) {
	if job != nil && job.Type == JobTypeMeetingJoin {
		_, d, ok, err := r.resolveExecutionBudget(context.Background(), r.findHandler(job.Type), job)
		if err != nil {
			return 0, true
		} // refused, never an unbounded fallback
		return d, ok
	}
	if d, ok := jobExecTimeout(job); ok {
		return d, true // explicit backend budget always wins
	}
	if job == nil {
		return 0, false
	}
	// A HANDLER-DECLARED deadline tier wins over the static maps below
	// (citadel-cli#1287). This replaces the old FILE_INDEX heavy-lane branch:
	// FILE_INDEX declares DeadlineLong. DeadlineUnset means "no declaration" and
	// defers to the maps, so every non-declaring job type is byte-identical.
	switch r.capabilitiesFor(job.Type).Deadline {
	case jobs.DeadlineUnbounded:
		return 0, false
	case jobs.DeadlineLong:
		return envTimeoutSeconds(jobTimeoutLongEnvVar, defaultLongJobTimeoutSeconds)
	case jobs.DeadlineDefault:
		return envTimeoutSeconds(jobTimeoutDefaultEnvVar, defaultJobTimeoutSeconds)
	}
	if _, unbounded := unboundedJobTypes[job.Type]; unbounded {
		return 0, false
	}
	if job.Type == JobTypeRunJobTemplate {
		return envTimeoutSeconds(jobTimeoutLongEnvVar, defaultLongJobTimeoutSeconds)
	}
	if _, long := longSessionJobTypes[job.Type]; long {
		return envTimeoutSeconds(jobTimeoutLongEnvVar, defaultLongJobTimeoutSeconds)
	}
	return envTimeoutSeconds(jobTimeoutDefaultEnvVar, defaultJobTimeoutSeconds)
}

// envTimeoutSeconds reads a seconds-valued env var, falling back to def. A value
// of 0 (or a negative/garbage value that we clamp) means "unbounded" and returns
// ok=false. A positive value returns that many seconds as a duration.
func envTimeoutSeconds(envVar string, def int) (time.Duration, bool) {
	secs := def
	if v := strings.TrimSpace(os.Getenv(envVar)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			secs = n
		}
	}
	if secs <= 0 {
		return 0, false
	}
	return time.Duration(secs) * time.Second, true
}

// ReclaimFloorMargin is the safety margin added on top of the resolved
// long-tier watchdog timeout when computing the direct-Redis stale-pending
// reclaim floor (citadel-cli#871/#998). It exists because reclaim
// eligibility and the per-job watchdog measure idle time from two DIFFERENT
// starting points: a message becomes reclaim-eligible counting from DELIVERY
// time (when XREADGROUP/XAUTOCLAIM handed it out), while the watchdog
// deadline in executeJob only starts counting from EXECUTION-START time
// (citadel-cli#908's claim/execute split put a real, if usually small, gap
// between those two moments -- lane admission/queueing on the serialized
// unbounded lane). A floor merely EQUAL to the watchdog ceiling would let
// reclaim-eligibility arrive first for any job that spent nonzero time
// queued before executing, defeating the whole point of deriving the floor
// from the watchdog in the first place. A package var (not a const) so
// tests can shrink it instead of sleeping real time.
var ReclaimFloorMargin = 10 * time.Minute

// StalePendingReclaimFloorFallback is the sane, large default
// ResolveStalePendingReclaimFloor falls back to when the long-tier watchdog
// itself is configured unbounded (WORKER_JOB_TIMEOUT_LONG_SECONDS=0): with
// no finite watchdog ceiling to exceed, no time-based floor can be proven
// safe against a genuinely unbounded job (see the residual-risk
// documentation on internal/redis.Client.ReclaimStalePendingOnQueue and the
// CLAUDE.md section this issue added). Deliberately the SAME value as
// internal/redis.StalePendingReclaimMinIdle's own built-in default --
// TestStalePendingReclaimFloorFallbackMatchesRedisDefault keeps the two in
// sync -- so turning the long-tier watchdog off does not silently WIDEN the
// reclaim exposure beyond what a node that never touches either knob
// already accepts.
const StalePendingReclaimFloorFallback = 4 * time.Hour

// ResolveStalePendingReclaimFloor computes the reclaim-eligibility floor
// RedisSource.Connect hands to internal/redis.Client.
// SetStalePendingReclaimMinIdle.
//
// internal/redis is a leaf package (must not import internal/worker -- see
// CLAUDE.md's ConfigDir()/leaf-package notes for the identical constraint
// elsewhere in this codebase) and so cannot itself read
// WORKER_JOB_TIMEOUT_LONG_SECONDS or otherwise resolve the long-tier
// watchdog's actual, operator-tunable ceiling. This function lives here,
// where jobTimeoutLongEnvVar/envTimeoutSeconds already do the resolution
// for resolveJobTimeout, and the caller threads the result across the
// package boundary as a plain time.Duration.
//
// The floor is STRICTLY GREATER than the resolved long-tier watchdog
// ceiling, by ReclaimFloorMargin -- not merely equal to it. This closes the
// bug the citadel-cli#998 review caught in the original hardcoded-4h
// constant: an operator who raises WORKER_JOB_TIMEOUT_LONG_SECONDS above 4h
// would otherwise make a healthy, still-executing MEETING_JOIN/COBROWSE
// deterministically eligible for reclaim before its own watchdog would ever
// fire. With this resolved dynamically (and the margin), every BOUNDED job
// type is always ACKed out of the PEL by its own watchdog abandon (routes
// to source.Fail) before it can become reclaim-eligible -- see
// ReclaimFloorMargin's doc comment for why equality alone would not be
// enough.
//
// When the long-tier watchdog is itself unbounded
// (WORKER_JOB_TIMEOUT_LONG_SECONDS=0), there is no finite ceiling to exceed,
// so this falls back to StalePendingReclaimFloorFallback -- a genuinely
// unbounded job that legitimately runs longer than that remains the
// documented residual exposure (see CLAUDE.md's Direct-Redis redelivery
// section), not something this function can close.
//
// MEETING_JOIN no longer uses the long tier: its finite #1505 budget can run
// past it. The floor therefore never drops below meetingReclaimFloor, so a
// healthy meeting's own budget and STUCK recovery both elapse before any
// self-claim can redeliver it.
func ResolveStalePendingReclaimFloor() time.Duration {
	floor := StalePendingReclaimFloorFallback
	if d, ok := envTimeoutSeconds(jobTimeoutLongEnvVar, defaultLongJobTimeoutSeconds); ok {
		floor = d + ReclaimFloorMargin
	}
	if meeting := meetingReclaimFloor(); meeting > floor {
		floor = meeting
	}
	return floor
}

// meetingReclaimFloor is the largest meeting STUCK point any valid profile can
// produce (Validate caps every phase at the ratified defaults), plus the margin.
func meetingReclaimFloor() time.Duration {
	maximum, err := meetingpolicy.Default().Maximum()
	if err != nil {
		return 0
	}
	return maximum.StuckAfter() + ReclaimFloorMargin
}

// ConsumerDeadAfterMargin is the safety margin added on top of the resolved
// DEFAULT-tier watchdog when computing the cross-consumer liveness
// threshold ResolveConsumerDeadAfter hands to internal/redis.Client.
// SetConsumerDeadAfter (citadel-cli#999). A live process only stops
// interacting with its consumer group (XREADGROUP/XCLAIM/XAUTOCLAIM) while
// the fetch loop (Runner.Run's dispatch switch) is itself blocked on a
// job's own execution -- either dispatched INLINE (maxConcurrency<=1) or
// synchronously acquiring a FULL semaphore-pool slot (`sem <- struct{}{}`,
// maxConcurrency>1). Every job type that can reach either of those two
// paths is, by construction, none of long-session, needsSerializedLane's
// superset (unboundedJobTypes plus the manifest/lockfile writers), or
// GPU-bound-with-a-tracker -- all three always dispatch onto their own
// lane/goroutine instead (see CLAUDE.md's "Node execution model" and
// "Long-session and GPU-bound jobs get a dedicated always-async lane"
// sections), so the resolved DEFAULT tier
// (jobTimeoutDefaultEnvVar/WORKER_JOB_TIMEOUT_SECONDS) is the true worst
// case such a job can block polling for -- UNLESS the backend attaches an
// explicit payload timeout_ms above that env ceiling (PR #552's opt-in
// per-job budget), the same pre-existing floor-vs-explicit-budget shape
// #998 already accepts for the message-idle floor, not newly introduced
// here. Without this margin, a liveness threshold merely EQUAL to the
// resolved ceiling would risk tripping on the synchronous claim-then-
// execute handoff itself (scheduling jitter between the watchdog's own
// deadline firing and the next poll actually landing) -- the identical
// reasoning ReclaimFloorMargin applies to the long-tier watchdog, just for
// the default tier and a different downstream consumer.
var ConsumerDeadAfterMargin = 5 * time.Minute

// ConsumerDeadAfterFallback is what ResolveConsumerDeadAfter falls back to
// when the default-tier watchdog is itself unbounded
// (WORKER_JOB_TIMEOUT_SECONDS=0): with no finite ceiling on how long such a
// job can legitimately block polling, no finite liveness threshold can be
// proven safe against it, mirroring StalePendingReclaimFloorFallback's
// identical reasoning for the long-tier watchdog. Deliberately the SAME
// value, for the same "don't silently widen exposure by turning a knob
// off" reason -- TestConsumerDeadAfterFallbackMatchesReclaimFloorFallback
// keeps them in sync.
const ConsumerDeadAfterFallback = StalePendingReclaimFloorFallback

// ResolveConsumerDeadAfter computes the cross-consumer liveness threshold
// RedisSource.Connect hands to internal/redis.Client.SetConsumerDeadAfter
// (citadel-cli#999). Mirrors ResolveStalePendingReclaimFloor's shape and
// the same leaf-package reasoning: internal/redis cannot itself read
// WORKER_JOB_TIMEOUT_SECONDS, so this function resolves it here and the
// caller threads the result across the package boundary.
//
// internal/redis.Client's own BlockMs-derived default (see
// defaultConsumerDeadAfter's doc comment there) is a REASONABLE default for
// a caller with no better signal, but it is not by itself safe against a
// job that blocks the fetch loop (inline, or on a full semaphore pool --
// see ConsumerDeadAfterMargin's doc comment for exactly which job types
// this applies to): a live process legitimately stops polling entirely
// while one runs, for up to the resolved DEFAULT-tier watchdog ceiling -- a
// threshold sized only off the poll interval would then falsely read that
// process as dead partway through an ordinary, healthy job. This function
// closes that gap the same way ResolveStalePendingReclaimFloor closes the
// analogous one for the message-idle floor: STRICTLY GREATER than the
// resolved ceiling, by ConsumerDeadAfterMargin.
func ResolveConsumerDeadAfter() time.Duration {
	d, ok := envTimeoutSeconds(jobTimeoutDefaultEnvVar, defaultJobTimeoutSeconds)
	if !ok {
		return ConsumerDeadAfterFallback
	}
	return d + ConsumerDeadAfterMargin
}

// jobTimeoutPayloadKey is the wire field the backend dispatcher injects to give
// a job a per-execution budget (aceteam#6000). It is a RELATIVE duration in
// milliseconds measured from the moment the worker begins executing the job --
// NOT an absolute epoch deadline. A relative duration is deliberate: nodes are
// user-owned hardware, so an absolute deadline would be hostage to clock skew
// between the backend and the node. Keep this string in sync with the backend
// (`python-backend/routes/aceteam_mcp_code.py`).
const jobTimeoutPayloadKey = "timeout_ms"

// jobExecTimeout extracts the optional per-job execution budget from a job
// payload. It returns (duration, true) only when jobTimeoutPayloadKey is present
// and strictly positive; every other case returns ok=false so the caller
// preserves the pre-existing no-timeout behavior exactly.
//
// This keeps the timeout strictly opt-in. Older backends that never set the
// field, and job types that are legitimately unbounded (model download, build,
// provision), are never capped -- there is deliberately no blanket ceiling.
func jobExecTimeout(job *Job) (time.Duration, bool) {
	if job == nil {
		return 0, false
	}
	raw, ok := job.executionField(jobTimeoutPayloadKey)
	if !ok {
		return 0, false
	}
	ms, ok := coerceToInt64(raw)
	if !ok || ms <= 0 {
		return 0, false
	}
	return time.Duration(ms) * time.Millisecond, true
}

// coerceToInt64 best-effort converts a JSON-decoded payload value to an int64.
// Redis payloads reach the worker via json.Unmarshal, so a numeric field is a
// float64; a payload assembled directly may carry int/int64/json.Number, and a
// stringly-typed transport may carry a decimal string. Anything else fails.
func coerceToInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case float32:
		return int64(n), true
	case int:
		return int64(n), true
	case int64:
		return n, true
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i, true
		}
		if f, err := n.Float64(); err == nil {
			return int64(f), true
		}
		return 0, false
	case string:
		if i, err := strconv.ParseInt(n, 10, 64); err == nil {
			return i, true
		}
		if f, err := strconv.ParseFloat(n, 64); err == nil {
			return int64(f), true
		}
		return 0, false
	default:
		return 0, false
	}
}

// deadlineExceededError marks a handler that was abandoned because it exceeded
// its per-job execution budget. It flows through the SAME terminal-error path
// as any other handler failure, so the backend dispatcher (subscribed to
// stream:v1:{jobId}) receives a fast, honest error instead of hanging until its
// own wait deadline.
type deadlineExceededError struct {
	timeout time.Duration
}

// huddleCancellationDrainTimeout bounds how long the watchdog waits for a
// cancelled HUDDLE_JOIN handler to finish its own bounded meetingd teardown.
// Returning before that result is known would let executeJob ACK cancellation
// while node teardown was still failed or in flight. Package-var for tests.
var huddleCancellationDrainTimeout = 35 * time.Second

func (e *deadlineExceededError) Error() string {
	return fmt.Sprintf(
		"job exceeded its execution deadline of %s and was abandoned by the worker",
		e.timeout,
	)
}

// completedHandlerResult resolves the select race where a handler result and
// the execution context are both ready. Heavy jobs are index writers: their
// hard cancellation must win so a partial/success result cannot mask shutdown
// or a deadline. Every other lane preserves the historical handler result,
// including HUDDLE_JOIN lifecycle sentinels that drive Ack/Nack recovery debt.
func completedHandlerResult(heavy bool, hardErr error, timeout time.Duration, result *JobResult, handlerErr error) (*JobResult, error) {
	if hardErr != nil && heavy {
		if errors.Is(hardErr, context.DeadlineExceeded) {
			return nil, &deadlineExceededError{timeout: timeout}
		}
		return nil, hardErr
	}
	// Preserve the pre-C1 non-heavy race behavior: an incidental handler error
	// arriving as its deadline elapses is reported as the clearer deadline error,
	// while a successful result still wins that same select race.
	if handlerErr != nil && errors.Is(hardErr, context.DeadlineExceeded) {
		return nil, &deadlineExceededError{timeout: timeout}
	}
	return result, handlerErr
}

// batchedCancelDrainTimeout bounds how long a cancelled batched inference job's
// handler may take to return its partial result.
const batchedCancelDrainTimeout = 2 * time.Second

// executeWithDeadline runs handler.Execute under a child context bounded by
// timeout (aceteam#6000).
//
// The handler runs in its own goroutine. If it honors context cancellation
// (e.g. SHELL_COMMAND via exec.CommandContext) the underlying child process is
// terminated; if it ignores cancellation the goroutine keeps running in the
// background while this function returns and the loop advances. Heavy-lane
// handlers are the deliberate exception: they retain their single-writer lane
// until actual goroutine exit, so an uncooperative FILE_INDEX fails closed by
// halting only the heavy lane instead of overlapping another index writer.
//
// On timeout it returns a *deadlineExceededError; the caller's existing failure
// path publishes the terminal error event and Nacks on the LIVE parent context
// (never the expired child) so the dispatcher receives a real error event.
func (r *Runner) executeWithDeadline(
	ctx context.Context,
	handler JobHandler,
	job *Job,
	stream StreamWriter,
	timeout time.Duration,
) (*JobResult, error) {
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// A handler that DECLARES the heavy lane retains its single-writer slot until
	// its goroutine really exits, so an uncooperative handler fails closed by
	// halting only the heavy lane rather than overlapping another writer
	// (citadel-cli#1287 — was the heavyLaneJobTypes allowlist). Read from the
	// handler in hand, not r.handlers, so a caller that passes the handler
	// directly (tests) resolves the same as production.
	heavy := capabilitiesOf(handler, job.Type).Lane == jobs.LaneHeavy || job.delivery != nil
	retainActualExit := heavy || job.Type == JobTypeMeetingJoin

	type handlerResult struct {
		result *JobResult
		err    error
	}
	// Buffered (size 1) so a handler that ignores cancellation and finishes
	// AFTER the deadline can still send its result and exit, rather than leaking
	// blocked on the channel forever.
	done := make(chan handlerResult, 1)
	go func() {
		result, err := r.executeObserved(execCtx, handler, job, stream)
		done <- handlerResult{result: result, err: err}
	}()

	select {
	case hr := <-done:
		if job.Type == JobTypeMeetingJoin && errors.Is(hr.err, jobs.ErrMeetingTeardownUnconfirmed) {
			return nil, hr.err
		}
		if durableSuccessDuringShutdown(job, ctx, execCtx, hr.result, hr.err) {
			return hr.result, nil
		}
		if job.delivery != nil && durableShutdown(ctx, execCtx) {
			return nil, ctx.Err()
		}
		return completedHandlerResult(retainActualExit, execCtx.Err(), timeout, hr.result, hr.err)
	case <-execCtx.Done():
		if !retainActualExit && inferenceCancellable(ctx, job) && errors.Is(context.Cause(execCtx), errJobCancelRequested) {
			// An inference job stopped by the platform's cancel flag
			// (aceteam-ai/aceteam#16052, citadel-cli#1571). Its handler closes the engine request
			// and returns at once with the usage counted up to the stop, which
			// the cancelled terminal carries so the work done is billed. Wait
			// briefly for that result; past the drain the job is abandoned as
			// before, with no usage.
			timer := time.NewTimer(batchedCancelDrainTimeout)
			select {
			case hr := <-done:
				timer.Stop()
				return hr.result, hr.err
			case <-timer.C:
			}
		}
		if retainActualExit {
			// A heavy handler owns the single dispatched-writer slot until its
			// goroutine really exits. An uncooperative handler intentionally holds
			// this call (and runner shutdown) fail-closed rather than overlapping
			// a second writer after an arbitrary escape timer.
			hr := <-done
			if job.Type == JobTypeMeetingJoin && errors.Is(hr.err, jobs.ErrMeetingTeardownUnconfirmed) {
				return nil, hr.err
			}
			if durableSuccessDuringShutdown(job, ctx, execCtx, hr.result, hr.err) {
				return hr.result, nil
			}
		} else if ticket, ok := execCtx.Value(executionTicketKey{}).(*executionTicket); ok {
			// An ordinary abandoned handler keeps the pre-#1505 contract: the
			// watchdog releases it, so a leaked goroutine never holds a ticket
			// that suppresses STALL or forces a STUCK restart mid-meeting.
			ticket.handlerFinished(false)
		}
		if job.delivery != nil && durableShutdown(ctx, execCtx) {
			return nil, ctx.Err()
		}
		if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
			r.log("error", "Job %s abandoned: exceeded execution deadline of %s", job.ID, timeout)
			return nil, &deadlineExceededError{timeout: timeout}
		}
		if job.Type == JobTypeHuddleJoin {
			// HUDDLE_JOIN owns a deterministic node session. Its handler observes
			// cancellation and performs a bounded DELETE before returning. Preserve
			// that result so executeJob can Nack teardown debt rather than ACKing
			// cancellation while an orphan remains. If the handler itself wedges,
			// ownership is unknown: the handler may be wedged before it persisted
			// local debt or established server intent. Surface outbox-unavailable so
			// executeJob Nacks; teardown-pending would raw-ACK on production sources
			// and could lose the only delivery.
			timer := time.NewTimer(huddleCancellationDrainTimeout)
			defer timer.Stop()
			select {
			case hr := <-done:
				return hr.result, hr.err
			case <-timer.C:
				return nil, errors.Join(execCtx.Err(), jobs.ErrHuddleLifecycleOutboxUnavailable)
			}
		}
		// Parent context cancelled (worker shutdown): surface the raw error so
		// the loop unwinds without misreporting a deadline breach.
		return nil, execCtx.Err()
	}
}

// A root stop racing an already successful return must not erase its terminal.
// Lease loss is checked separately by executeJob; an earlier job watchdog
// deadline still wins and retains the same actual-exit custody.
func durableSuccessDuringShutdown(job *Job, parent, execution context.Context, result *JobResult, err error) bool {
	if job.delivery == nil || parent.Err() == nil || err != nil || result == nil || result.Status != JobStatusSuccess {
		return false
	}
	return durableShutdown(parent, execution)
}

// An execution deadline inherited from the worker lifetime is shutdown. A
// shorter, independently elapsed job watchdog remains a fatal job deadline.
func durableShutdown(parent, execution context.Context) bool {
	if parent.Err() == nil {
		return false
	}
	if !errors.Is(execution.Err(), context.DeadlineExceeded) {
		return true
	}
	parentDeadline, ok := parent.Deadline()
	executionDeadline, _ := execution.Deadline()
	return ok && parentDeadline.Equal(executionDeadline)
}
