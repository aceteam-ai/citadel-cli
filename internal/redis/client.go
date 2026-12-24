// Package redis provides high-performance Redis Streams and Pub/Sub functionality
// for the Citadel worker job queue system.
//
// This package is designed for high-throughput job routing to AceTeam's private
// GPU cloud infrastructure. Key design choices:
//
//   - Uses Redis Streams with consumer groups for reliable, distributed job processing
//   - Supports horizontal scaling across multiple Citadel worker instances
//   - Publishes streaming responses via Redis Pub/Sub for real-time results
//   - Implements Dead Letter Queue (DLQ) handling for failed jobs
//
// The Citadel worker (Go) handles private GPU infrastructure routing, while the
// Python worker handles lightweight external API calls (OpenAI, Anthropic, etc.).
package redis

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/jobprivacy"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// StreamEvent represents an event published to Redis Pub/Sub for streaming responses.
type StreamEvent struct {
	Version   string                 `json:"version"`
	Type      string                 `json:"type"` // "start", "chunk", "end", "error", "cancelled"
	JobID     string                 `json:"jobId"`
	RayID     string                 `json:"rayId,omitempty"`
	Timestamp string                 `json:"timestamp"`
	Data      map[string]interface{} `json:"data,omitempty"`
}

// ErrDurableControlRequired leaves unsupported deliveries pending. Direct Redis
// has no authenticated original-claim completion/renewal authority.
var ErrDurableControlRequired = errors.New("durable delivery requires authenticated HTTP control")

// Job represents a job read from Redis Streams.
type Job struct {
	media     *jobprivacy.MediaPayload
	MessageID string
	JobID     string
	Type      string
	Payload   map[string]interface{}
	// RawPayload keeps the original stream bytes for request digests, not wire output.
	RawPayload []byte `json:"-"`
	RawData    map[string]interface{}
	EnqueuedAt string // JQS-Core: original enqueue timestamp, preserved for DLQ
}

// NodeMeta holds node identity metadata injected into every stream event.
type NodeMeta struct {
	NodeID   string `json:"node_id"`
	NodeName string `json:"node_name"`
}

// Client wraps Redis operations for the job queue system.
type Client struct {
	durableRefusals atomic.Uint64
	client          *redis.Client
	workerID        string
	queueName       string
	consumerGroup   string
	blockMs         int
	maxAttempts     int
	nodeMeta        *NodeMeta

	// reclaimMinIdle is the effective floor ReclaimStalePendingOnQueue uses.
	// Defaults to the package var StalePendingReclaimMinIdle at construction
	// time (a safe, self-contained default for a caller with no better
	// signal), but internal/worker.RedisSource.Connect overrides it via
	// SetStalePendingReclaimMinIdle with an env-aware, watchdog-derived value
	// -- see that setter's doc comment for why this package cannot compute
	// that value itself.
	reclaimMinIdle time.Duration

	// consumerDeadAfter is how long a PEL entry's OWNING CONSUMER (not the
	// message itself) must have gone without any interaction with this
	// stream's consumer group before ReclaimStalePendingOnQueue will treat
	// it as provably dead and steal a CROSS-consumer entry from it
	// (citadel-cli#999). Defaults to a value derived from blockMs at
	// construction time (see defaultConsumerDeadAfter); overridable via
	// SetConsumerDeadAfter. Never consulted for a SELF-owned entry -- see
	// ReclaimStalePendingOnQueue's doc comment for why self-claims skip this
	// check entirely.
	consumerDeadAfter time.Duration

	// consumerLiveness resolves which consumers in a group are provably dead.
	// nil selects defaultConsumerLiveness (real XINFO CONSUMERS against
	// c.client). Overridable via SetConsumerLivenessChecker -- the seam
	// tests use to exercise the cross-consumer reclaim decision without
	// depending on miniredis's incomplete XINFO CONSUMERS "idle" semantics
	// (miniredis only updates a consumer's idle/inactive timestamps from an
	// explicit XCLAIM, not from XREADGROUP -- so a consumer that only ever
	// polls via XREADGROUP looks permanently "never seen" there, unlike real
	// Redis).
	consumerLiveness ConsumerLivenessFunc
}

// ConsumerLivenessFunc reports which consumers in group (on queue) are
// PROVABLY dead -- i.e. have not interacted with this stream's consumer
// group (any XREADGROUP, XCLAIM, or XAUTOCLAIM call, successful or not) in
// at least deadAfter. Only a name present in the returned set with value
// true is eligible to have its pending entries stolen by
// ReclaimStalePendingOnQueue; every other consumer (present with false, or
// simply absent from the map) must be treated as "cannot prove death" and
// is never claimed from. A non-nil error means liveness could not be
// determined at all for ANY consumer; callers must treat that the same as
// an empty map -- fail open, assume everyone is alive.
type ConsumerLivenessFunc func(ctx context.Context, queue, group string, deadAfter time.Duration) (dead map[string]bool, err error)

// defaultConsumerDeadAfterMargin and defaultConsumerDeadAfterFloor bound the
// package default for consumerDeadAfter, computed from the client's own
// blockMs (the interval a healthy consumer re-polls at) in NewClient. This
// default is sized ONLY for ordinary poll jitter/network blips between
// polls -- it is NOT by itself safe against a live process that stops
// polling entirely for a longer, but still legitimate, stretch (blocking
// the fetch loop on an inline job -- see ReclaimStalePendingOnQueue's doc
// comment). internal/worker.RedisSource.Connect overrides it via
// SetConsumerDeadAfter with an env-aware value (ResolveConsumerDeadAfter)
// that also accounts for that; this construction-time default only applies
// to a caller with no such override (tests, or a future non-worker caller
// of this package that never runs inline-dispatched jobs at all). The
// floor exists for a caller with a tiny or zero blockMs (tests,
// misconfiguration) so the threshold is never so small that ordinary poll
// jitter alone reads as "dead".
const (
	defaultConsumerDeadAfterMargin = 20
	defaultConsumerDeadAfterFloor  = 2 * time.Minute
)

// defaultConsumerDeadAfter computes NewClient's consumerDeadAfter default
// from blockMs. A package-level func (not inlined) so tests can pin it
// directly.
func defaultConsumerDeadAfter(blockMs int) time.Duration {
	if blockMs <= 0 {
		return defaultConsumerDeadAfterFloor
	}
	margin := time.Duration(blockMs) * time.Millisecond * defaultConsumerDeadAfterMargin
	if margin < defaultConsumerDeadAfterFloor {
		return defaultConsumerDeadAfterFloor
	}
	return margin
}

// ClientConfig holds configuration for the Redis client.
type ClientConfig struct {
	URL           string
	Password      string
	QueueName     string
	ConsumerGroup string
	BlockMs       int
	MaxAttempts   int
}

// NewClient creates a new Redis client for the job queue.
func NewClient(cfg ClientConfig) *Client {
	if cfg.ConsumerGroup == "" {
		cfg.ConsumerGroup = "citadel-workers"
	}
	if cfg.BlockMs == 0 {
		cfg.BlockMs = 5000 // 5 seconds default
	}
	if cfg.MaxAttempts == 0 {
		cfg.MaxAttempts = 3
	}

	return &Client{
		workerID:          fmt.Sprintf("citadel-%s", uuid.New().String()[:8]),
		queueName:         cfg.QueueName,
		consumerGroup:     cfg.ConsumerGroup,
		blockMs:           cfg.BlockMs,
		maxAttempts:       cfg.MaxAttempts,
		reclaimMinIdle:    StalePendingReclaimMinIdle,
		consumerDeadAfter: defaultConsumerDeadAfter(cfg.BlockMs),
	}
}

// SetStalePendingReclaimMinIdle overrides this client's reclaim-eligibility
// floor for ReclaimStalePending(OnQueue). This package is a leaf and must
// not import internal/worker (see CLAUDE.md's ConfigDir()/leaf-package
// notes for the identical constraint elsewhere in this codebase), so it
// cannot itself read WORKER_JOB_TIMEOUT_LONG_SECONDS or resolve the
// long-tier watchdog's actual ceiling -- the caller (internal/worker.
// RedisSource.Connect, via ResolveStalePendingReclaimFloor) computes that
// env-aware value and hands it across the package boundary through this
// setter. A zero or negative duration is ignored (keeps the current value)
// rather than disabling the floor outright, since "no floor at all" is not
// a value any caller should be able to reach through this seam.
func (c *Client) SetStalePendingReclaimMinIdle(d time.Duration) {
	if d <= 0 {
		return
	}
	c.reclaimMinIdle = d
}

// SetConsumerDeadAfter overrides this client's cross-consumer liveness
// threshold (see consumerDeadAfter's doc comment). A zero or negative
// duration is ignored, same rule as SetStalePendingReclaimMinIdle and for
// the same reason: "no threshold at all" is not a value any caller should
// be able to reach through this seam.
//
// NewClient's own BlockMs-derived default (defaultConsumerDeadAfter) is
// sized only for ordinary poll jitter and is NOT by itself safe against an
// INLINE job blocking the fetch loop for up to the default-tier watchdog
// ceiling (WORKER_JOB_TIMEOUT_SECONDS) -- this package cannot read that env
// var itself (leaf-package constraint, see SetStalePendingReclaimMinIdle's
// doc comment for the identical reasoning). internal/worker.RedisSource.
// Connect calls this setter with the env-aware, watchdog-derived value from
// ResolveConsumerDeadAfter, the same cross-package-boundary pattern
// SetStalePendingReclaimMinIdle already uses.
func (c *Client) SetConsumerDeadAfter(d time.Duration) {
	if d <= 0 {
		return
	}
	c.consumerDeadAfter = d
}

// SetConsumerLivenessChecker overrides the function ReclaimStalePendingOnQueue
// uses to determine which cross-consumer PEL owners are provably dead. Tests
// use this to inject a fake liveness signal rather than depending on
// miniredis's incomplete XINFO CONSUMERS semantics (see consumerLiveness's
// doc comment). Passing nil restores the default (real XINFO CONSUMERS).
func (c *Client) SetConsumerLivenessChecker(fn ConsumerLivenessFunc) {
	c.consumerLiveness = fn
}

// Connect establishes connection to Redis.
func (c *Client) Connect(ctx context.Context, url, password string) error {
	opts, err := redis.ParseURL(url)
	if err != nil {
		return fmt.Errorf("failed to parse Redis URL: %w", err)
	}

	if password != "" {
		opts.Password = password
	}

	c.client = redis.NewClient(opts)

	// Verify connection
	if err := c.client.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("failed to connect to Redis: %w", err)
	}

	return nil
}

// EnsureConsumerGroup creates the consumer group if it doesn't exist.
func (c *Client) EnsureConsumerGroup(ctx context.Context) error {
	// Try to create consumer group from beginning of stream
	err := c.client.XGroupCreateMkStream(ctx, c.queueName, c.consumerGroup, "0").Err()
	if err != nil {
		// Ignore "BUSYGROUP" error (group already exists)
		if !strings.Contains(err.Error(), "BUSYGROUP") {
			return fmt.Errorf("failed to create consumer group: %w", err)
		}
	}
	return nil
}

// EnsureConsumerGroups creates consumer groups for multiple queues.
func (c *Client) EnsureConsumerGroups(ctx context.Context, queues []string) error {
	for _, queue := range queues {
		err := c.client.XGroupCreateMkStream(ctx, queue, c.consumerGroup, "0").Err()
		if err != nil {
			if !strings.Contains(err.Error(), "BUSYGROUP") {
				return fmt.Errorf("failed to create consumer group for %s: %w", queue, err)
			}
		}
	}
	return nil
}

// NonBlockingMs is the block value that makes a read return immediately (no
// server-side XREADGROUP BLOCK). go-redis omits the BLOCK option when the block
// duration is negative, so a negative millisecond count is a non-blocking read.
// Used by the push-wake drain (issue #7270): on a wake nudge the worker reads
// its per-node stream once, right now, instead of waiting out the poll block.
const NonBlockingMs = -1

// ReadJob reads the next available job from the stream using XREADGROUP.
// Returns nil if no job is available within the block timeout.
func (c *Client) ReadJob(ctx context.Context) (*Job, error) {
	return c.ReadJobBlock(ctx, c.blockMs)
}

// ReadJobBlock is ReadJob with an explicit block timeout (ms). Pass
// NonBlockingMs for an immediate, non-blocking read (issue #7270).
func (c *Client) ReadJobBlock(ctx context.Context, blockMs int) (*Job, error) {
	streams, err := c.client.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group:    c.consumerGroup,
		Consumer: c.workerID,
		Streams:  []string{c.queueName, ">"},
		Count:    1,
		Block:    time.Duration(blockMs) * time.Millisecond,
	}).Result()

	if err != nil {
		if err == redis.Nil {
			return nil, nil // No message available
		}
		return nil, fmt.Errorf("failed to read from stream: %w", err)
	}

	if len(streams) == 0 || len(streams[0].Messages) == 0 {
		return nil, nil
	}

	msg := streams[0].Messages[0]
	return c.parseMessage(msg)
}

// ReadJobMulti reads the next available job from multiple streams using XREADGROUP.
// Returns the job and the queue it came from, or nil if no job is available.
func (c *Client) ReadJobMulti(ctx context.Context, queues []string) (*Job, string, error) {
	return c.ReadJobMultiBlock(ctx, queues, c.blockMs)
}

// ReadJobMultiBlock is ReadJobMulti with an explicit block timeout (ms). Pass
// NonBlockingMs for an immediate, non-blocking read (issue #7270).
func (c *Client) ReadJobMultiBlock(ctx context.Context, queues []string, blockMs int) (*Job, string, error) {
	if len(queues) == 0 {
		return nil, "", fmt.Errorf("no queues specified")
	}

	// Build streams arg: [queue1, queue2, ..., ">", ">", ...]
	streamArgs := make([]string, 0, len(queues)*2)
	streamArgs = append(streamArgs, queues...)
	for range queues {
		streamArgs = append(streamArgs, ">")
	}

	streams, err := c.client.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group:    c.consumerGroup,
		Consumer: c.workerID,
		Streams:  streamArgs,
		Count:    1,
		Block:    time.Duration(blockMs) * time.Millisecond,
	}).Result()

	if err != nil {
		if err == redis.Nil {
			return nil, "", nil
		}
		return nil, "", fmt.Errorf("failed to read from streams: %w", err)
	}

	for _, stream := range streams {
		if len(stream.Messages) > 0 {
			job, err := c.parseMessage(stream.Messages[0])
			if errors.Is(err, ErrDurableControlRequired) {
				continue
			}
			if err != nil {
				return nil, "", err
			}
			return job, stream.Stream, nil
		}
	}

	return nil, "", nil
}

// StalePendingReclaimMinIdle is the package-level DEFAULT for how long a
// delivered-but-unacknowledged message must sit idle in the consumer
// group's pending-entries list (PEL) before ReclaimStalePending(OnQueue)
// will consider stealing it (via XPENDING + a targeted XCLAIM -- see that
// method's doc comment for the citadel-cli#999 cross-consumer liveness gate
// layered on top of this floor) and make it eligible for redelivery
// (citadel-cli issue #871). It is only what a *new* Client is constructed
// with; internal/worker.RedisSource.Connect immediately overrides it per
// instance, via SetStalePendingReclaimMinIdle, with an env-aware value
// derived from the actual resolved long-tier watchdog ceiling
// (internal/worker.ResolveStalePendingReclaimFloor) -- see that function's
// doc comment for the exact formula and why a fixed constant here is not
// enough on its own (citadel-cli#998 review).
//
// This mechanism exists because XREADGROUP's ">" ID NEVER returns an
// already-delivered message again -- not to a replacement consumer after a
// crash, and not even back to the SAME consumer that originally read it
// (verified against miniredis, a Redis-protocol reimplementation: see
// internal/redis's TestXReadGroupNeverRedeliversAlreadyDeliveredMessage).
// Without an explicit reclaim step somewhere in the read path,
// RedisSource.Nack's "don't ACK, let it retry" comment was aspirational:
// the message just sits in the PEL forever, nothing ever reads it again,
// and it never reaches the DLQ either. That turns issue #826's willRetry()
// suppression of the terminal "error" stream event into a PERMANENT
// silence bug (the backend waits forever for a stream event that will
// never arrive) rather than the "deferred until the next attempt or the
// DLQ" behavior it was designed around.
//
// This constant alone is NOT the safety guarantee against stealing a live
// bounded job -- see ResolveStalePendingReclaimFloor for why an operator-
// tunable watchdog timeout requires the floor to be resolved dynamically,
// with a margin, rather than hardcoded here.
//
// A package var (not a const) so tests can shrink it instead of sleeping
// real time.
var StalePendingReclaimMinIdle = 4 * time.Hour

// ReclaimStalePending is ReclaimStalePendingOnQueue for the client's primary
// (single-queue) configuration.
func (c *Client) ReclaimStalePending(ctx context.Context) (*Job, error) {
	return c.ReclaimStalePendingOnQueue(ctx, c.queueName)
}

// reclaimCandidateScanLimit bounds how many stale (idle >= reclaimMinIdle)
// PEL entries ReclaimStalePendingOnQueue inspects via XPENDING per call. A
// cross-consumer candidate whose owner turns out to be alive is skipped
// (not claimed), so a single call may need to look past more than one
// candidate to find one that is actually claimable; this bounds that scan
// so one poll can never turn into an unbounded XPENDING page walk.
const reclaimCandidateScanLimit = 50

// ReclaimStalePendingOnQueue attempts to steal exactly one message from
// queue's pending-entries list (PEL) that has been idle at least this
// client's reclaimMinIdle (StalePendingReclaimMinIdle by default, or the
// env-aware value SetStalePendingReclaimMinIdle installed), reassigning it
// to this client's own consumer name. Returns (nil, nil) whenever nothing
// is eligible -- the overwhelming common case on every poll -- so callers
// can unconditionally fall through to their normal read.
//
// A successful claim increments the message's delivery count (matching
// XAUTOCLAIM's pre-#999 behavior, verified against miniredis: internal/
// redis's TestReclaimStalePendingOnQueue) -- so the existing DLQ cutoff
// (deliveryCount >= MaxAttempts in RedisSource's nextSingle/nextMulti) and
// willRetry's retry signal (internal/worker/runner.go) both continue to work
// completely unmodified. This method only supplies the missing "does
// redelivery actually happen at all" half described in
// StalePendingReclaimMinIdle's doc comment.
//
// citadel-cli#999 fix: a stale entry is no longer claimed unconditionally.
// SELF-owned entries (Consumer == c.workerID) are claimed exactly as
// before -- a self-claim can never cause cross-process double-execution
// (there is only one process involved), and #871/#998's whole point is
// making a Nacked-but-never-redelivered message from THIS SAME process
// eventually retry, which requires exactly this path to keep working
// unconditionally. A CROSS-consumer entry (owned by some other consumer
// name -- i.e. a different `citadel work` process sharing this consumer
// group, the horizontal-scaling case) is claimed ONLY when that owning
// consumer is independently confirmed dead via consumerLiveness (real
// XINFO CONSUMERS by default) -- idle, with no XREADGROUP/XCLAIM/XAUTOCLAIM
// interaction on this group, for at least consumerDeadAfter. A live
// process keeps re-polling for new work whenever it isn't itself blocked on
// a job's own execution -- either dispatched INLINE (maxConcurrency<=1) or
// synchronously acquiring a FULL semaphore-pool slot (maxConcurrency>1) --
// and that blocking window is itself bounded by the resolved DEFAULT-tier
// watchdog: every job type that can reach either of those paths is, by
// construction, none of long-session, needsSerializedLane's superset
// (the unbounded-lane job types plus the manifest/lockfile writers), or
// GPU-bound-with-a-tracker -- all three always dispatch onto their own
// lane/goroutine instead (internal/worker/runner.go's dispatch switch).
// consumerDeadAfter's production value (internal/worker.
// ResolveConsumerDeadAfter) is derived to exceed THAT ceiling too, not just
// the poll interval -- see its doc comment -- so this distinguishes "the
// owning process crashed" from "the owning process is fine, just mid-poll
// or mid-execution" without needing any per-job signal. Liveness that
// cannot be determined at all (a lookup error, or the consumer simply
// absent from XINFO CONSUMERS' result) fails OPEN -- never claimed -- per
// ConsumerLivenessFunc's contract; this method tries the next stale
// candidate instead of aborting the whole call.
//
// This closes citadel-cli#999's gap (1) (cross-consumer steal of a still-
// executing job) for any consumer XINFO CONSUMERS can prove dead. It does
// NOT fully close gap (2) (a healthy UNBOUNDED job on the SAME process that
// outlives roughly (MaxAttempts-1) reclaim cycles still gets MoveToDLQ'd) --
// though in practice this also narrows gap (2), since a self-claim now only
// happens for entries genuinely owned by this same live process, unchanged
// from before. A dedicated per-job-type opt-out for gap (2) remains a
// separate, not-yet-built follow-up (see CLAUDE.md's Direct-Redis
// redelivery section).
func (c *Client) ReclaimStalePendingOnQueue(ctx context.Context, queue string) (*Job, error) {
	candidates, err := c.client.XPendingExt(ctx, &redis.XPendingExtArgs{
		Stream: queue,
		Group:  c.consumerGroup,
		Idle:   c.reclaimMinIdle,
		Start:  "-",
		End:    "+",
		Count:  reclaimCandidateScanLimit,
	}).Result()
	if err != nil {
		if err == redis.Nil {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to list stale pending entries on %s: %w", queue, err)
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	// Only pay for a consumer-liveness lookup when at least one candidate
	// actually needs it -- the common single-process case (every stale
	// candidate is self-owned) never calls XINFO CONSUMERS at all.
	needsLiveness := false
	for _, p := range candidates {
		if p.Consumer != c.workerID {
			needsLiveness = true
			break
		}
	}
	var dead map[string]bool
	if needsLiveness {
		// Error deliberately ignored: dead stays nil, and the per-candidate
		// check below treats "not found in a nil/empty map" as "cannot
		// prove death" -- fail open, exactly per ConsumerLivenessFunc's
		// contract.
		dead, _ = c.deadConsumers(ctx, queue)
	}

	for _, p := range candidates {
		if p.Consumer != c.workerID && !dead[p.Consumer] {
			continue
		}

		msgs, claimErr := c.client.XClaim(ctx, &redis.XClaimArgs{
			Stream:   queue,
			Group:    c.consumerGroup,
			Consumer: c.workerID,
			MinIdle:  c.reclaimMinIdle,
			Messages: []string{p.ID},
		}).Result()
		if claimErr != nil {
			if claimErr == redis.Nil {
				continue // raced with someone else claiming it first
			}
			return nil, fmt.Errorf("failed to claim stale pending message %s on %s: %w", p.ID, queue, claimErr)
		}
		if len(msgs) == 0 {
			continue // no longer idle enough by the time we claimed -- raced
		}
		return c.parseMessage(msgs[0])
	}

	return nil, nil
}

// deadConsumers resolves consumerLiveness (or defaultConsumerLiveness when
// unset) for queue's consumer group.
func (c *Client) deadConsumers(ctx context.Context, queue string) (map[string]bool, error) {
	if c.consumerLiveness != nil {
		return c.consumerLiveness(ctx, queue, c.consumerGroup, c.consumerDeadAfter)
	}
	return defaultConsumerLiveness(ctx, c.client, queue, c.consumerGroup, c.consumerDeadAfter)
}

// defaultConsumerLiveness is the production ConsumerLivenessFunc: a single
// XINFO CONSUMERS call, classifying every consumer whose Idle (real Redis:
// ms since its last attempted XREADGROUP/XCLAIM/XAUTOCLAIM interaction with
// this group, successful or not) is at least deadAfter as dead. A negative
// Idle (miniredis's sentinel for "never interacted", see consumerLiveness's
// doc comment) is always < deadAfter and so is never dead -- fail open.
func defaultConsumerLiveness(ctx context.Context, client *redis.Client, queue, group string, deadAfter time.Duration) (map[string]bool, error) {
	consumers, err := client.XInfoConsumers(ctx, queue, group).Result()
	if err != nil {
		return nil, fmt.Errorf("failed to list consumers for %s/%s: %w", queue, group, err)
	}
	dead := make(map[string]bool, len(consumers))
	for _, cons := range consumers {
		dead[cons.Name] = cons.Idle >= deadAfter
	}
	return dead, nil
}

// AckJobOnQueue acknowledges a message on a specific queue (for multi-queue mode).
func (c *Client) AckJobOnQueue(ctx context.Context, queue, messageID string) error {
	return c.client.XAck(ctx, queue, c.consumerGroup, messageID).Err()
}

// RequeueUnservedOnQueue gives an unpinned inference delivery back to the
// shared stream immediately. The script copies the original stream fields
// verbatim, ACKs the old delivery and deletes the old entry atomically; a stopped
// worker therefore cannot strand the job in its pending list for the ordinary
// stale-reclaim window. The original is deleted for every job type, not only the
// ones that carry a page or other secret: once the copy is published and the
// delivery acknowledged, nothing reads the original again (the delivery count
// lives in the pending list, which the ACK already cleared; the copy is a new
// entry with its own), and leaving it would strand a second copy of the payload
// for every hop. The stream has one consumer group, so the delete cannot take an
// entry away from another group. It only acts on an entry still owned by this consumer, so a second
// Nack cannot create a duplicate. An llm_inference copy still carries the
// conversation, because the next node needs it to run the job; that copy is
// deleted at its own terminal ACK (AckFileFetchJob), like the original would be. Durable deliveries use the HTTP control
// path instead and must never call this method.
func (c *Client) RequeueUnservedOnQueue(ctx context.Context, queue, messageID string) error {
	if queue == "" {
		queue = c.queueName
	}
	if queue == "" || messageID == "" {
		return fmt.Errorf("missing unserved delivery address")
	}
	const script = `
local pending = redis.call('XPENDING', KEYS[1], ARGV[1], ARGV[2], ARGV[2], 1)
if #pending ~= 1 or pending[1][1] ~= ARGV[2] or pending[1][2] ~= ARGV[3] then return 0 end
local original = redis.call('XRANGE', KEYS[1], ARGV[2], ARGV[2])
if #original ~= 1 then return redis.error_reply('unserved stream entry missing') end
redis.call('XADD', KEYS[1], '*', unpack(original[1][2]))
redis.call('XACK', KEYS[1], ARGV[1], ARGV[2])
redis.call('XDEL', KEYS[1], ARGV[2])
return 1`
	result, err := c.client.Eval(ctx, script, []string{queue}, c.consumerGroup, messageID, c.workerID).Int()
	if err != nil {
		return fmt.Errorf("requeue unserved delivery: %w", err)
	}
	if result != 1 {
		return fmt.Errorf("unserved delivery no longer owned by this consumer")
	}
	return nil
}

// GetDeliveryCountOnQueue returns the delivery count for a message on a specific queue.
func (c *Client) GetDeliveryCountOnQueue(ctx context.Context, queue, messageID string) (int64, error) {
	pending, err := c.client.XPendingExt(ctx, &redis.XPendingExtArgs{
		Stream: queue,
		Group:  c.consumerGroup,
		Start:  messageID,
		End:    messageID,
		Count:  1,
	}).Result()

	if err != nil {
		return 0, err
	}

	if len(pending) > 0 {
		return pending[0].RetryCount, nil
	}

	return 0, nil
}

// MoveToDLQFromQueue moves a failed message to the DLQ, specifying the source queue.
func (c *Client) MoveToDLQFromQueue(ctx context.Context, queue string, job *Job, reason string) error {
	// Build DLQ name preserving full tag context
	// jobs:v1:tag:gpu:rtx4090 -> dlq:v1:tag:gpu:rtx4090
	// jobs:v1:cpu-general -> dlq:v1:cpu-general
	var dlqName string
	if strings.HasPrefix(queue, "jobs:v1:") {
		dlqName = "dlq:v1:" + strings.TrimPrefix(queue, "jobs:v1:")
	} else {
		parts := strings.Split(queue, ":")
		dlqName = fmt.Sprintf("dlq:v1:%s", parts[len(parts)-1])
	}

	fields := map[string]interface{}{
		"original_message_id": job.MessageID,
		"original_queue":      queue,
		"reason":              jobprivacy.Text(job.Type, job.diagnosticPayload(), reason),
		"moved_at":            time.Now().UTC().Format(time.RFC3339),
		"worker_id":           c.workerID,
		"jobId":               job.JobID,
	}

	// JQS-Core Section 7.2.1: preserve enqueuedAt in DLQ entry
	if job.EnqueuedAt != "" {
		fields["enqueuedAt"] = job.EnqueuedAt
	} else if ea, ok := job.RawData["enqueuedAt"].(string); ok {
		fields["enqueuedAt"] = ea
	}

	if payloadBytes, err := json.Marshal(jobprivacy.Payload(job.Type, job.diagnosticPayload())); err == nil {
		fields["payload"] = string(payloadBytes)
	}

	return c.client.XAdd(ctx, &redis.XAddArgs{
		Stream: dlqName,
		Values: fields,
	}).Err()
}

// parseMessage converts a Redis stream message to a Job.
func (c *Client) parseMessage(msg redis.XMessage) (*Job, error) {
	for name := range msg.Values {
		for _, field := range []string{"protocol", "dispatchId", "requestDigest", "claimToken", "leaseEpoch"} {
			if strings.EqualFold(name, field) {
				c.durableRefusals.Add(1)
				return nil, ErrDurableControlRequired
			}
		}
	}

	job := &Job{
		MessageID: msg.ID,
		RawData:   make(map[string]interface{}),
	}

	// Copy raw data
	for k, v := range msg.Values {
		job.RawData[k] = v
	}

	// Extract jobId
	if jobID, ok := msg.Values["jobId"].(string); ok {
		job.JobID = jobID
	}

	// Extract type
	if jobType, ok := msg.Values["type"].(string); ok {
		job.Type = jobType
	}

	// Extract enqueuedAt timestamp (preserved for DLQ entries)
	if enqueuedAt, ok := msg.Values["enqueuedAt"].(string); ok {
		job.EnqueuedAt = enqueuedAt
	}

	// Parse payload JSON
	if payloadStr, ok := msg.Values["payload"].(string); ok {
		var payload map[string]interface{}
		if err := json.Unmarshal([]byte(payloadStr), &payload); err != nil {
			if job.Type == "" || job.Type == jobprivacy.MediaGenerate || job.Type == jobprivacy.FileFetch {
				return nil, jobprivacy.DeliveryErrorContext("failed to parse job payload", err)
			}
			return nil, fmt.Errorf("failed to parse job payload: %w", err)
		}
		job.Payload = payload
		job.RawPayload = []byte(payloadStr)

		// Also extract type from payload if not at top level
		if job.Type == "" {
			if t, ok := payload["type"].(string); ok {
				job.Type = t
			}
		}
	}
	// Keep byte-valued authoritative input too, without changing the legacy
	// string-only decoder above. Never reconstruct bytes from the parsed map.
	if payloadBytes, ok := msg.Values["payload"].([]byte); ok {
		job.RawPayload = bytes.Clone(payloadBytes)
	}

	job.sealMedia()
	return job, nil
}

// AckJob acknowledges a successfully processed message.
func (c *Client) AckJob(ctx context.Context, messageID string) error {
	return c.client.XAck(ctx, c.queueName, c.consumerGroup, messageID).Err()
}

// GetDeliveryCount returns the number of times a message has been delivered.
func (c *Client) GetDeliveryCount(ctx context.Context, messageID string) (int64, error) {
	pending, err := c.client.XPendingExt(ctx, &redis.XPendingExtArgs{
		Stream: c.queueName,
		Group:  c.consumerGroup,
		Start:  messageID,
		End:    messageID,
		Count:  1,
	}).Result()

	if err != nil {
		return 0, err
	}

	if len(pending) > 0 {
		return pending[0].RetryCount, nil
	}

	return 0, nil
}

// MoveToDLQ moves a failed message to the Dead Letter Queue.
func (c *Client) MoveToDLQ(ctx context.Context, job *Job, reason string) error {
	dlqName := c.getDLQName()

	fields := map[string]interface{}{
		"original_message_id": job.MessageID,
		"original_queue":      c.queueName,
		"reason":              jobprivacy.Text(job.Type, job.diagnosticPayload(), reason),
		"moved_at":            time.Now().UTC().Format(time.RFC3339),
		"worker_id":           c.workerID,
		"jobId":               job.JobID,
	}

	// JQS-Core Section 7.2.1: preserve enqueuedAt in DLQ entry
	if job.EnqueuedAt != "" {
		fields["enqueuedAt"] = job.EnqueuedAt
	} else if ea, ok := job.RawData["enqueuedAt"].(string); ok {
		fields["enqueuedAt"] = ea
	}

	// Include original payload
	if payloadBytes, err := json.Marshal(jobprivacy.Payload(job.Type, job.diagnosticPayload())); err == nil {
		fields["payload"] = string(payloadBytes)
	}

	return c.client.XAdd(ctx, &redis.XAddArgs{
		Stream: dlqName,
		Values: fields,
	}).Err()
}

// getDLQName returns the Dead Letter Queue name for this queue.
func (c *Client) getDLQName() string {
	// Extract queue suffix (e.g., "gpu-general" from "jobs:v1:gpu-general")
	parts := strings.Split(c.queueName, ":")
	suffix := parts[len(parts)-1]
	return fmt.Sprintf("dlq:v1:%s", suffix)
}

// PublishStreamEvent publishes a streaming event to Redis Pub/Sub.
func (c *Client) PublishStreamEvent(ctx context.Context, jobID, rayID, eventType string, data map[string]interface{}) error {
	eventJSON, err := c.StreamEventJSON(jobID, rayID, eventType, data)
	if err != nil {
		return err
	}
	return c.PublishStreamEventJSON(ctx, jobID, eventJSON)
}

// StreamEventJSON builds the exact stream:v1 envelope PublishStreamEvent
// publishes, including the node identity metadata. A caller that both
// publishes and retains an event uses it so the two copies are byte-identical.
func (c *Client) StreamEventJSON(jobID, rayID, eventType string, data map[string]interface{}) ([]byte, error) {
	// Inject node identity metadata into every event for operator attribution
	if c.nodeMeta != nil {
		if data == nil {
			data = make(map[string]interface{})
		}
		data["meta"] = c.nodeMeta
	}

	event := StreamEvent{
		Version:   "1.0",
		Type:      eventType,
		JobID:     jobID,
		RayID:     rayID,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Data:      data,
	}

	eventJSON, err := json.Marshal(event)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal stream event: %w", err)
	}
	return eventJSON, nil
}

// PublishStreamEventJSON publishes an envelope built by StreamEventJSON on the
// job's stream:v1 channel.
func (c *Client) PublishStreamEventJSON(ctx context.Context, jobID string, eventJSON []byte) error {
	return c.client.Publish(ctx, fmt.Sprintf("stream:v1:%s", jobID), eventJSON).Err()
}

// RetainTerminalEvent stores eventJSON under key with the given TTL, first
// writer wins (SET NX EX). It reports whether this call stored the value; a key
// that already holds a terminal event is left untouched, so a later terminal
// write for the same job (a retried publish, or a refused redelivery) can never
// replace the first result (citadel-cli#1553).
func (c *Client) RetainTerminalEvent(ctx context.Context, key string, eventJSON []byte, ttl time.Duration) (bool, error) {
	return c.client.SetNX(ctx, key, eventJSON, ttl).Result()
}

// PublishClaimed publishes a "claimed" event for a job, emitted the moment the
// worker reads it off the queue (before handler execution). The backend
// dispatcher (aceteam#6000) uses it to fast-fail a wedged/dead node that never
// claims, instead of waiting the full result budget.
func (c *Client) PublishClaimed(ctx context.Context, jobID, rayID, agentVersion string) error {
	return c.PublishStreamEvent(ctx, jobID, rayID, "claimed", map[string]interface{}{
		"agent_version": agentVersion,
	})
}

// PublishStart publishes a "start" event for a job.
func (c *Client) PublishStart(ctx context.Context, jobID, rayID, message string) error {
	return c.PublishStreamEvent(ctx, jobID, rayID, "start", map[string]interface{}{
		"message": message,
	})
}

// PublishChunk publishes a "chunk" event for streaming responses.
func (c *Client) PublishChunk(ctx context.Context, jobID, rayID, content string, index int) error {
	return c.PublishStreamEvent(ctx, jobID, rayID, "chunk", map[string]interface{}{
		"content": content,
		"index":   index,
	})
}

// PublishEnd publishes an "end" event when job completes.
func (c *Client) PublishEnd(ctx context.Context, jobID, rayID string, result map[string]interface{}) error {
	return c.PublishStreamEvent(ctx, jobID, rayID, "end", map[string]interface{}{
		"result": result,
	})
}

// PublishError publishes an "error" event when job fails.
func (c *Client) PublishError(ctx context.Context, jobID, rayID, errMsg string, recoverable bool) error {
	return c.PublishStreamEvent(ctx, jobID, rayID, "error", map[string]interface{}{
		"error":       errMsg,
		"recoverable": recoverable,
	})
}

// PublishCancelled publishes a "cancelled" terminal event when a job is cancelled.
func (c *Client) PublishCancelled(ctx context.Context, jobID, rayID, reason string) error {
	return c.PublishStreamEvent(ctx, jobID, rayID, "cancelled", map[string]interface{}{
		"reason": reason,
	})
}

// IsJobCancelled checks whether a cancellation flag exists for the given job.
// The producer sets key "job:cancelled:{jobId}" to signal cancellation.
func (c *Client) IsJobCancelled(ctx context.Context, jobID string) (bool, error) {
	key := fmt.Sprintf("job:cancelled:%s", jobID)
	result, err := c.client.Exists(ctx, key).Result()
	if err != nil {
		return false, err
	}
	return result > 0, nil
}

// progressHashTTL bounds job:<id>:progress so a crashed, cancelled, or completed
// job's last progress snapshot self-expires rather than leaking a key forever
// (aceteam#10876 C1, design 2a.3: 7-day TTL).
const progressHashTTL = 7 * 24 * time.Hour

// SetJobProgress mirrors the latest progress event into the Redis hash
// job:<id>:progress with a bounded TTL, for the polled progress route
// (aceteam#10876 A3). The nested "counts" map is JSON-encoded to a single hash
// field since Redis hash values are scalars. Best-effort by contract (the
// pub/sub "progress" event is the primary path); a failure is returned so the
// caller can log it, but callers treat it as non-fatal.
func (c *Client) SetJobProgress(ctx context.Context, jobID string, event map[string]interface{}) error {
	key := fmt.Sprintf("job:%s:progress", jobID)
	fields := make(map[string]interface{}, len(event)+2)
	for k, v := range event {
		switch v.(type) {
		case map[string]any, []any, map[string]int:
			if b, err := json.Marshal(v); err == nil {
				fields[k] = string(b)
				continue
			}
		}
		fields[k] = v
	}
	fields["worker_id"] = c.workerID
	fields["updated_at"] = time.Now().UTC().Format(time.RFC3339)
	if err := c.client.HSet(ctx, key, fields).Err(); err != nil {
		return err
	}
	return c.client.Expire(ctx, key, progressHashTTL).Err()
}

// SetJobStatus stores job status in Redis (simpler than Supabase for now).
func (c *Client) SetJobStatus(ctx context.Context, jobID, status string, data map[string]interface{}) error {
	key := fmt.Sprintf("job:%s:status", jobID)

	fields := map[string]interface{}{
		"status":     status,
		"worker_id":  c.workerID,
		"updated_at": time.Now().UTC().Format(time.RFC3339),
	}

	for k, v := range data {
		fields[k] = v
	}

	return c.client.HSet(ctx, key, fields).Err()
}

// WatchWake subscribes to a Pub/Sub channel and invokes onWake for every
// message received, until ctx is cancelled (issue #7270). It is the direct-Redis
// half of push-based dispatch: the backend PUBLISHes a nudge on the node's wake
// channel after a targeted XADD, and this fires onWake so the consume loop drains
// its per-node stream immediately instead of waiting out its ~5s poll block.
//
// Best-effort by contract: the ~5s poll remains the correctness backstop, so a
// dropped subscription only costs latency, never a job. The subscribe itself is
// synchronous (so a bad channel surfaces immediately); message delivery then runs
// in a background goroutine that exits on ctx cancellation.
func (c *Client) WatchWake(ctx context.Context, channel string, onWake func()) error {
	pubsub := c.client.Subscribe(ctx, channel)
	// Wait for the subscribe to be confirmed so a failure is returned to the
	// caller rather than swallowed in the goroutine.
	if _, err := pubsub.Receive(ctx); err != nil {
		_ = pubsub.Close()
		return fmt.Errorf("failed to subscribe to wake channel %s: %w", channel, err)
	}
	ch := pubsub.Channel()
	go func() {
		defer pubsub.Close()
		for {
			select {
			case <-ctx.Done():
				return
			case _, ok := <-ch:
				if !ok {
					return
				}
				onWake()
			}
		}
	}()
	return nil
}

// Close closes the Redis connection.
func (c *Client) Close() error {
	if c.client != nil {
		return c.client.Close()
	}
	return nil
}

// WorkerID returns the unique worker identifier.
func (c *Client) WorkerID() string {
	return c.workerID
}

// QueueName returns the queue name this client is configured for.
func (c *Client) QueueName() string {
	return c.queueName
}

// MaxAttempts returns the maximum retry attempts before DLQ.
func (c *Client) MaxAttempts() int {
	return c.maxAttempts
}

// SetNodeMeta sets the node identity metadata that will be included in all stream events.
func (c *Client) SetNodeMeta(nodeID, nodeName string) {
	c.nodeMeta = &NodeMeta{NodeID: nodeID, NodeName: nodeName}
}

// DrainDurableRefusals transfers direct-read refusal telemetry to the owning
// source. It never changes pending entries, execution authority or disposition.
// A multi-stream read can skip an unsupported entry and still return a legacy
// job from another stream in the same batch, without losing this count.
func (c *Client) DrainDurableRefusals() uint64 { return c.durableRefusals.Swap(0) }
