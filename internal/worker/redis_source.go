package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/jobprivacy"
	redisclient "github.com/aceteam-ai/citadel-cli/internal/redis"
)

// maskRedisURL masks the password in a Redis URL for safe logging.
// redis://:password@host:port -> redis://***@host:port
func maskRedisURL(redisURL string) string {
	u, err := url.Parse(redisURL)
	if err != nil {
		// If parsing fails, just show the scheme and a placeholder
		if strings.HasPrefix(redisURL, "redis://") {
			return "redis://***"
		}
		return "***"
	}
	// If there's a password, mask it
	if _, hasPass := u.User.Password(); hasPass {
		u.User = url.UserPassword(u.User.Username(), "***")
	}
	return u.String()
}

// RedisSource implements JobSource for Redis Streams.
// This is the job source for AceTeam's private GPU cloud infrastructure.
// Supports consuming from multiple queues simultaneously for tag-based routing.
type RedisSource struct {
	deliveryRefusals
	client       *redisclient.Client
	config       RedisSourceConfig
	primaryQueue string // client's boot-time single-queue read target

	// mu guards queueNames, which is read by the run loop (Next) and may be
	// appended to at runtime by AddQueue (e.g. /agent/resubscribe, issue #236).
	mu         sync.RWMutex
	queueNames []string // resolved list of queues to consume from
	// A node that just rejected an unpinned inference delivery yields that
	// shared queue briefly, giving a serving peer the first chance to claim
	// the atomic replacement entry. The queue remains subscribed and is
	// polled again after the cooldown if no peer was available.
	unservedPauseUntil map[string]time.Time
	yielding           map[string]bool // blocks new reads while earlier reads drain
	activeReads        map[string]int  // reads already in flight when a queue is yielded

	// wake, when set (via EnableWake), makes Next return immediately on a
	// per-node Pub/Sub nudge instead of waiting out the blocking poll (issue
	// #7270). Nil for the normal poll-only path.
	wake *wakePump
}

// RedisSourceConfig holds configuration for RedisSource.
type RedisSourceConfig struct {
	// PinnedQueue also constrains later AddQueue calls, not just boot routing.
	PinnedQueue string
	// URL is the Redis connection URL
	URL string

	// Password is the Redis password (optional)
	Password string

	// QueueName is the Redis Stream to consume from (single queue, backwards compat)
	QueueName string

	// QueueNames is the list of Redis Streams to consume from (multi-queue mode)
	// If set, QueueName is ignored.
	QueueNames []string

	// ConsumerGroup is the consumer group name (default: "citadel-workers")
	ConsumerGroup string

	// BlockMs is how long to wait for a job before returning nil (default: 5000)
	BlockMs int

	// MaxAttempts is the maximum retry count before DLQ (default: 3)
	MaxAttempts int

	// LogFn is an optional callback for logging (if nil, prints to stdout)
	LogFn func(level, msg string)
}

// NewRedisSource creates a new Redis Streams job source.
func NewRedisSource(cfg RedisSourceConfig) *RedisSource {
	if cfg.ConsumerGroup == "" {
		cfg.ConsumerGroup = "citadel-workers"
	}
	if cfg.BlockMs == 0 {
		cfg.BlockMs = 5000
	}
	if cfg.MaxAttempts == 0 {
		cfg.MaxAttempts = 3
	}

	// Resolve queue names: prefer QueueNames, fall back to QueueName
	var queues []string
	if cfg.PinnedQueue != "" {
		queues = []string{cfg.PinnedQueue}
	} else if len(cfg.QueueNames) > 0 {
		queues = cfg.QueueNames
	} else if cfg.QueueName != "" {
		queues = []string{cfg.QueueName}
	} else {
		queues = []string{"jobs:v1:gpu-general"}
	}

	return &RedisSource{
		config:     cfg,
		queueNames: queues,
	}
}

// Name returns the source identifier.
func (s *RedisSource) Name() string {
	return "redis"
}

// log outputs a message - uses LogFn callback if set, otherwise prints to stdout/stderr.
func (s *RedisSource) log(level, format string, args ...interface{}) {
	msg := fmt.Sprintf(format, args...)
	if s.config.LogFn != nil {
		s.config.LogFn(level, msg)
	} else {
		fmt.Printf("%s\n", msg)
	}
}

// Connect establishes connection to Redis.
func (s *RedisSource) Connect(ctx context.Context) error {
	for _, queue := range s.snapshotQueues() {
		if isWorkerControlQueue(queue) {
			return fmt.Errorf("worker control requires authenticated API transport")
		}
	}
	// Use first queue as the "primary" for the client config (backwards compat)
	s.primaryQueue = s.queueNames[0]
	s.client = redisclient.NewClient(redisclient.ClientConfig{
		URL:           s.config.URL,
		Password:      s.config.Password,
		QueueName:     s.primaryQueue,
		ConsumerGroup: s.config.ConsumerGroup,
		BlockMs:       s.config.BlockMs,
		MaxAttempts:   s.config.MaxAttempts,
	})

	if err := s.client.Connect(ctx, s.config.URL, s.config.Password); err != nil {
		return fmt.Errorf("failed to connect to Redis: %w", err)
	}

	// Install the env-aware stale-pending reclaim floor (issue #871/#998
	// review) so a bounded job (MEETING_JOIN/COBROWSE) is never reclaim-
	// eligible before its own watchdog would have already ACKed it out of
	// the PEL, even if WORKER_JOB_TIMEOUT_LONG_SECONDS is raised above the
	// package default. See ResolveStalePendingReclaimFloor's doc comment.
	s.client.SetStalePendingReclaimMinIdle(ResolveStalePendingReclaimFloor())

	// Install the env-aware cross-consumer liveness threshold (issue #999)
	// so a live process blocking the fetch loop on an inline job is never
	// mistaken for a dead consumer before its own DEFAULT-tier watchdog
	// would have fired, even if WORKER_JOB_TIMEOUT_SECONDS is raised above
	// internal/redis's BlockMs-derived default. See
	// ResolveConsumerDeadAfter's doc comment.
	s.client.SetConsumerDeadAfter(ResolveConsumerDeadAfter())

	// Create consumer groups for all queues
	if err := s.client.EnsureConsumerGroups(ctx, s.queueNames); err != nil {
		return fmt.Errorf("failed to create consumer groups: %w", err)
	}

	s.log("info", "   - Redis: %s", maskRedisURL(s.config.URL))
	s.log("info", "   - Worker ID: %s", s.client.WorkerID())
	if len(s.queueNames) == 1 {
		s.log("info", "   - Queue: %s", s.queueNames[0])
	} else {
		s.log("info", "   - Queues (%d):", len(s.queueNames))
		for _, q := range s.queueNames {
			s.log("info", "     - %s", q)
		}
	}
	s.log("info", "   - Consumer group: %s", s.config.ConsumerGroup)
	return nil
}

// Next blocks until a job is available or context is cancelled.
//
// With push-wake enabled (EnableWake), it delegates to the wakePump so a
// per-node nudge triggers an immediate non-blocking drain; otherwise it does a
// single blocking read at the configured BlockMs (the unchanged poll-only path).
func (s *RedisSource) Next(ctx context.Context) (*Job, error) {
	if w := s.getWake(); w != nil {
		return w.next(ctx)
	}
	return s.readOnce(ctx, s.config.BlockMs)
}

// getWake reads the wake pump under mu. EnableWake may be called from a
// different goroutine than the run loop (e.g. /agent/resubscribe), so the
// pointer is guarded like queueNames rather than read racily.
func (s *RedisSource) getWake() *wakePump {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.wake
}

// readOnce performs exactly one read of the subscribed queue(s) with the given
// block timeout (redisclient.NonBlockingMs for an immediate read). It is the
// core used by both the poll-only path and the wakePump's blocking/non-blocking
// closures.
func (s *RedisSource) readOnce(ctx context.Context, blockMs int) (*Job, error) {
	for _, queue := range s.snapshotQueues() {
		if isWorkerControlQueue(queue) {
			return nil, fmt.Errorf("worker control requires authenticated API transport")
		}
	}
	queues := s.beginPoll(time.Now())
	defer s.endPoll(queues)
	if len(queues) == 0 {
		if blockMs == redisclient.NonBlockingMs {
			return nil, nil
		}
		// All subscribed queues are temporarily yielded. Respect the poll
		// cadence and cancellation instead of spinning while peers work.
		wait := time.Duration(blockMs) * time.Millisecond
		if wait <= 0 || wait > time.Second {
			wait = time.Second
		}
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, nil
		}
	}
	// nextSingle uses the client's boot-time primary queue. Dynamic removal or
	// a temporary yield can leave only a different subscribed queue.
	if len(queues) == 1 && queues[0] == s.primaryQueue {
		return s.nextSingle(ctx, queues[0], blockMs)
	}
	return s.nextMulti(ctx, queues, blockMs)
}

const unservedQueueYield = 30 * time.Second

func (s *RedisSource) beginPoll(now time.Time) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	queues := make([]string, 0, len(s.queueNames))
	for _, queue := range s.queueNames {
		if s.yielding[queue] || now.Before(s.unservedPauseUntil[queue]) {
			continue
		}
		queues = append(queues, queue)
		if s.activeReads == nil {
			s.activeReads = make(map[string]int)
		}
		s.activeReads[queue]++
	}
	return queues
}

func (s *RedisSource) endPoll(queues []string) {
	s.mu.Lock()
	for _, queue := range queues {
		s.activeReads[queue]--
		if s.activeReads[queue] == 0 {
			delete(s.activeReads, queue)
		}
	}
	s.mu.Unlock()
}

func (s *RedisSource) pollQueues(now time.Time) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	queues := make([]string, 0, len(s.queueNames))
	for _, queue := range s.queueNames {
		if s.yielding[queue] || now.Before(s.unservedPauseUntil[queue]) {
			continue
		}
		queues = append(queues, queue)
	}
	return queues
}

func (s *RedisSource) yieldUnservedQueue(queue string, now time.Time) string {
	if queue == "" {
		if queues := s.snapshotQueues(); len(queues) > 0 {
			queue = queues[0]
		}
	}
	s.mu.Lock()
	if s.unservedPauseUntil == nil {
		s.unservedPauseUntil = make(map[string]time.Time)
	}
	if s.yielding == nil {
		s.yielding = make(map[string]bool)
	}
	s.yielding[queue] = true
	s.unservedPauseUntil[queue] = now.Add(unservedQueueYield)
	s.mu.Unlock()
	return queue
}

// A read that began before the pause can still be blocked inside
// XREADGROUP. Wait for it to finish before publishing the replacement, so
// this same source cannot claim its own requeue while a serving peer polls.
func (s *RedisSource) waitForQueueDrain(ctx context.Context, queue string) error {
	defer func() {
		s.mu.Lock()
		delete(s.yielding, queue)
		s.unservedPauseUntil[queue] = time.Now().Add(unservedQueueYield)
		s.mu.Unlock()
	}()
	for {
		s.mu.RLock()
		active := s.activeReads[queue]
		s.mu.RUnlock()
		if active == 0 {
			return nil
		}
		timer := time.NewTimer(25 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// EnableWake subscribes to the node's Pub/Sub wake channel and routes Next
// through the wakePump so a targeted-dispatch nudge is consumed immediately
// (issue #7270). Idempotent-ish: a second call is ignored. Best-effort — on a
// subscribe failure it returns the error and leaves the source in its normal
// poll-only mode (the ~5s poll remains the backstop).
func (s *RedisSource) EnableWake(ctx context.Context, channel string) error {
	if channel == "" || s.client == nil || s.getWake() != nil {
		return nil
	}
	pump := newWakePump(
		func(c context.Context) (*Job, error) { return s.readOnce(c, s.config.BlockMs) },
		func(c context.Context) (*Job, error) { return s.readOnce(c, redisclient.NonBlockingMs) },
	)
	if err := s.client.WatchWake(ctx, channel, pump.signal); err != nil {
		return err
	}
	pump.start(ctx)
	s.mu.Lock()
	if s.wake != nil { // lost a race with a concurrent EnableWake; keep the winner
		s.mu.Unlock()
		return nil
	}
	s.wake = pump
	s.mu.Unlock()
	s.log("info", "   - Push-wake enabled: %s", channel)
	return nil
}

// snapshotQueues returns a stable copy of the queue list for one poll cycle,
// so concurrent AddQueue calls (e.g. /agent/resubscribe) don't race the loop.
func (s *RedisSource) snapshotQueues() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]string(nil), s.queueNames...)
}

// nextSingle reads from a single queue (original behavior).
func (s *RedisSource) nextSingle(ctx context.Context, queue string, blockMs int) (*Job, error) {
	defer func() { s.recordN(s.client.DrainDurableRefusals(), s.log) }()
	// Reclaim a stale pending entry (issue #871) before doing a normal read.
	// This is the ONLY thing that ever redelivers a Nacked-but-unacked
	// message in direct-Redis mode -- see StalePendingReclaimMinIdle's doc
	// comment. Best-effort: a reclaim error never fails the poll, it just
	// falls through to the ordinary read.
	redisJob, err := s.client.ReclaimStalePendingOnQueue(ctx, queue)
	if errors.Is(err, redisclient.ErrDurableControlRequired) {
		redisJob, err = nil, nil
	}
	if redisJob != nil && hasDurableCarrier(redisJob.RawData) {
		s.record(s.log)
		redisJob = nil
	}
	if err != nil {
		s.log("warning", "   - Failed to reclaim stale pending job on %s: %v", queue, err)
		redisJob = nil
	}
	if redisJob == nil {
		redisJob, err = s.client.ReadJobBlock(ctx, blockMs)
		if errors.Is(err, redisclient.ErrDurableControlRequired) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("failed to read job from Redis: %w", err)
		}
	}

	if redisJob == nil {
		return nil, nil
	}

	if hasDurableCarrier(redisJob.RawData) {
		s.record(s.log)
		return nil, nil
	}

	// Check delivery count for DLQ handling
	deliveryCount, deliveryCountErr := s.client.GetDeliveryCount(ctx, redisJob.MessageID)
	if int(deliveryCount) >= s.client.MaxAttempts() {
		s.log("warning", "   - Job %s exceeded max attempts (%d), moving to DLQ",
			redisJob.JobID, s.client.MaxAttempts())
		if err := s.client.MoveToDLQ(ctx, redisJob, "Exceeded max retry attempts"); err != nil {
			s.log("error", "   - Failed to move job to DLQ: %v", err)
		}
		if err := s.ackDelivery(ctx, redisJob.Type, redisJob.Payload, queue, redisJob.MessageID); err != nil {
			return nil, err
		}
		return nil, nil
	}

	job := s.convertJob(redisJob)
	job.SourceQueue = queue
	// Delivery-count signal for the runner's Nack-vs-terminal-publish decision
	// (issue #826): this is the ONLY source that can see a real per-message
	// Redis delivery count, so it is the only one that populates it. See
	// runner.go's willRetry for how this is consumed.
	//
	// Only populated when the lookup actually succeeded. GetDeliveryCount
	// returns (0, nil) on "no pending entry found" AND (0, non-nil) on a real
	// XPENDING error, and those two zeros are indistinguishable here. Before
	// this field existed, a spurious 0 from a lookup error was harmless (it
	// only affected the DLQ check above, which fails open toward processing).
	// Populating Metadata on THAT same zero would make willRetry read a
	// lookup error as "attempt 1 of N, definitely more retries coming" and
	// suppress the terminal-error publish even on a job's actual final
	// attempt -- reintroducing the #559 symptom (backend waits on a stream
	// event that never arrives) via a transient Redis error rather than a
	// bug. Leaving MaxAttempts at its zero value on error routes through
	// willRetry's own "no signal, don't guess" fallback instead.
	if deliveryCountErr == nil {
		job.Metadata.Attempts = int(deliveryCount)
		job.Metadata.MaxAttempts = s.client.MaxAttempts()
	}
	return job, nil
}

// nextMulti reads from multiple queues simultaneously.
func (s *RedisSource) nextMulti(ctx context.Context, queues []string, blockMs int) (*Job, error) {
	defer func() { s.recordN(s.client.DrainDurableRefusals(), s.log) }()
	// Reclaim a stale pending entry (issue #871) on any of the subscribed
	// queues before doing a normal read. See nextSingle's comment and
	// StalePendingReclaimMinIdle's doc comment for why this is needed at all.
	var redisJob *redisclient.Job
	var sourceQueue string
	for _, q := range queues {
		reclaimed, err := s.client.ReclaimStalePendingOnQueue(ctx, q)
		if errors.Is(err, redisclient.ErrDurableControlRequired) {
			continue
		}
		if reclaimed != nil && hasDurableCarrier(reclaimed.RawData) {
			s.record(s.log)
			continue
		}
		if err != nil {
			s.log("warning", "   - Failed to reclaim stale pending job on %s: %v", q, err)
			continue
		}
		if reclaimed != nil {
			redisJob = reclaimed
			sourceQueue = q
			break
		}
	}

	if redisJob == nil {
		var err error
		redisJob, sourceQueue, err = s.client.ReadJobMultiBlock(ctx, queues, blockMs)
		if errors.Is(err, redisclient.ErrDurableControlRequired) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("failed to read job from Redis: %w", err)
		}
	}

	if redisJob == nil {
		return nil, nil
	}

	if hasDurableCarrier(redisJob.RawData) {
		s.record(s.log)
		return nil, nil
	}

	// Check delivery count for DLQ handling
	deliveryCount, deliveryCountErr := s.client.GetDeliveryCountOnQueue(ctx, sourceQueue, redisJob.MessageID)
	if int(deliveryCount) >= s.client.MaxAttempts() {
		s.log("warning", "   - Job %s exceeded max attempts (%d), moving to DLQ",
			redisJob.JobID, s.client.MaxAttempts())
		if err := s.client.MoveToDLQFromQueue(ctx, sourceQueue, redisJob, "Exceeded max retry attempts"); err != nil {
			s.log("error", "   - Failed to move job to DLQ: %v", err)
		}
		if err := s.ackDelivery(ctx, redisJob.Type, redisJob.Payload, sourceQueue, redisJob.MessageID); err != nil {
			return nil, err
		}
		return nil, nil
	}

	job := s.convertJob(redisJob)
	job.SourceQueue = sourceQueue
	// See nextSingle's comment: same delivery-count signal (and the same
	// "only populate on a successful lookup" guard), multi-queue path.
	if deliveryCountErr == nil {
		job.Metadata.Attempts = int(deliveryCount)
		job.Metadata.MaxAttempts = s.client.MaxAttempts()
	}
	return job, nil
}

// convertJob converts a redis.Job to a worker.Job.
func (s *RedisSource) convertJob(rj *redisclient.Job) *Job {
	job := &Job{
		media:      rj.PrivateMediaPayload(),
		ID:         rj.JobID,
		Type:       rj.Type,
		Payload:    rj.Payload,
		RawPayload: bytes.Clone(rj.RawPayload),
		Source:     "redis",
		MessageID:  rj.MessageID,
	}
	if job.media == nil {
		job.media = jobprivacy.CaptureMedia(rj.Type, rj.Payload, rj.RawPayload, rj.RawData)
	}
	// Extract rayId: check RawData first (top-level stream field), then payload
	if rayID, ok := rj.RawData["rayId"].(string); ok && rayID != "" {
		job.RayID = rayID
	} else if rj.Payload != nil {
		if rayID, ok := rj.Payload["rayId"].(string); ok {
			job.RayID = rayID
		}
	}
	if job.media != nil {
		job.RayID = privateMediaRayID(job.media)
	}
	job.sealMedia()
	return job
}

// Ack acknowledges successful job completion.
func (s *RedisSource) Ack(ctx context.Context, job *Job) error {
	s.client.SetJobStatus(ctx, job.ID, "completed", nil)
	return s.ackDelivery(ctx, job.Type, job.Payload, job.SourceQueue, job.MessageID)
}

// Nack indicates job failure.
// For Redis, this updates status but does NOT ACK - allowing retry or DLQ.
func (s *RedisSource) Nack(ctx context.Context, job *Job, err error) error {
	var unserved *InferenceUnservedError
	if errors.As(err, &unserved) {
		if statusErr := s.client.SetJobStatus(ctx, job.ID, "retry", map[string]any{"reason": "engine_not_serving"}); statusErr != nil {
			return statusErr
		}
		queue := s.yieldUnservedQueue(job.SourceQueue, time.Now())
		if drainErr := s.waitForQueueDrain(ctx, queue); drainErr != nil {
			return drainErr
		}
		if requeueErr := s.client.RequeueUnservedOnQueue(ctx, job.SourceQueue, job.MessageID); requeueErr != nil {
			return requeueErr
		}
		return nil
	}
	s.client.SetJobStatus(ctx, job.ID, "failed", jobprivacy.FailureData(job.Type, job.diagnosticPayload(), err, nil))
	// Don't ACK - let it retry or go to DLQ on next read
	return nil
}

// DeferHuddleTeardown records a truthful non-terminal state and ACKs this
// delivery. AceTeam's durable lifecycle reconciler owns fresh cleanup-only
// deliveries on the exact node queue, so the generic max-attempts DLQ must not
// be the recovery owner for node teardown debt.
func (s *RedisSource) DeferHuddleTeardown(ctx context.Context, job *Job, err error) error {
	return s.AckHuddleCoordinatorTerminal(ctx, job)
}

// AckHuddleCoordinatorTerminal removes only the source delivery. AceTeam owns
// durable job status and terminal publication after accepting terminal intent.
func (s *RedisSource) AckHuddleCoordinatorTerminal(ctx context.Context, job *Job) error {
	if job.SourceQueue != "" {
		return s.client.AckJobOnQueue(ctx, job.SourceQueue, job.MessageID)
	}
	return s.client.AckJob(ctx, job.MessageID)
}

func (s *RedisSource) DeferHuddleTerminalIntent(ctx context.Context, job *Job, err error) error {
	if statusErr := s.client.SetJobStatus(ctx, job.ID, "retry", map[string]any{
		"reason": "huddle_terminal_intent_pending",
		"error":  err.Error(),
	}); statusErr != nil {
		return statusErr
	}
	if job.SourceQueue != "" {
		return s.client.AckJobOnQueue(ctx, job.SourceQueue, job.MessageID)
	}
	return s.client.AckJob(ctx, job.MessageID)
}

// Fail is a terminal failure: record "failed" status (with structured data) and
// ACK the message so it is removed from the consumer group's PEL. Used for
// failures that will never succeed on retry (e.g. an unsupported job type),
// preventing the message from being redelivered and re-failing forever.
func (s *RedisSource) Fail(ctx context.Context, job *Job, err error, data map[string]any) error {
	status := jobprivacy.FailureData(job.Type, job.diagnosticPayload(), err, data)
	s.client.SetJobStatus(ctx, job.ID, "failed", status)
	return s.ackDelivery(ctx, job.Type, job.Payload, job.SourceQueue, job.MessageID)
}

// Close cleanly disconnects from Redis.
func (s *RedisSource) Close() error {
	if s.client != nil {
		return s.client.Close()
	}
	return nil
}

// Client returns the underlying Redis client for stream writing.
func (s *RedisSource) Client() *redisclient.Client {
	return s.client
}

// ConsumerGroup returns the consumer group the source consumes as.
func (s *RedisSource) ConsumerGroup() string {
	return s.config.ConsumerGroup
}

// QueueNames returns the list of queues being consumed.
func (s *RedisSource) QueueNames() []string {
	return s.snapshotQueues()
}

// AddQueue appends an additional queue to consume from after Connect.
//
// Used to subscribe to the worker's per-node shell stream once the node's
// Headscale ID is known (issue #3914), which happens after the source is built
// and connected. The consumer group (and stream, via MKSTREAM) is created
// immediately so the platform dispatcher's consumer-presence check can see the
// stream; the consumer itself registers on the next multi-queue XREADGROUP.
// Guarded by mu so it is safe to call at runtime (e.g. /agent/resubscribe,
// issue #236) concurrently with the run loop, which reads via snapshotQueues.
// A blank or already-present queue is ignored. Returns an error only if the
// consumer group cannot be created.
func (s *RedisSource) AddQueue(ctx context.Context, queue string) error {
	if isWorkerControlQueue(queue) {
		return fmt.Errorf("worker control requires authenticated API transport")
	}
	if s.config.PinnedQueue != "" && queue != s.config.PinnedQueue {
		return fmt.Errorf("control worker cannot subscribe to another stream")
	}
	if queue == "" {
		return nil
	}
	s.mu.RLock()
	for _, q := range s.queueNames {
		if q == queue {
			s.mu.RUnlock()
			return nil
		}
	}
	s.mu.RUnlock()
	if s.client != nil {
		if err := s.client.EnsureConsumerGroups(ctx, []string{queue}); err != nil {
			return fmt.Errorf("failed to create consumer group for %s: %w", queue, err)
		}
	}
	s.mu.Lock()
	s.queueNames = append(s.queueNames, queue)
	s.mu.Unlock()
	s.log("info", "   - Added queue: %s", queue)
	return nil
}

// RemoveQueue stops future polls on a shared queue. Pending entries are left
// in the consumer group for a serving peer to reclaim.
func (s *RedisSource) RemoveQueue(queue string) error {
	if s.config.PinnedQueue != "" && queue == s.config.PinnedQueue {
		return fmt.Errorf("cannot remove pinned control queue")
	}
	s.mu.Lock()
	for i, q := range s.queueNames {
		if q == queue {
			s.queueNames = append(s.queueNames[:i], s.queueNames[i+1:]...)
			s.mu.Unlock()
			s.log("info", "   - Left queue: %s", queue)
			return nil
		}
	}
	s.mu.Unlock()
	return nil
}

// IsJobCancelled checks whether a job has been cancelled by the producer.
func (s *RedisSource) IsJobCancelled(ctx context.Context, jobID string) bool {
	cancelled, err := s.client.IsJobCancelled(ctx, jobID)
	if err != nil {
		s.log("warning", "Failed to check cancellation for %s: %v", jobID, err)
		return false
	}
	return cancelled
}

// Ensure RedisSource implements JobSource
var _ JobSource = (*RedisSource)(nil)
