// Package peercompute is the in-process caller node modules use to run
// embeddings and short chat completions on the owner's OWN peer nodes over the
// mesh (aceteam#16045 S5). It adds no protocol: embeddings go through the
// peer-service borrow contract (internal/serviceborrow, POST
// /borrow/embedding/v1/embeddings) and chat goes through the peer gateway's
// chat route (/v1/chat/completions, the same route `citadel mesh chat` uses).
//
// # Same owner only, never hosted
//
// Every peer is reached through a serviceborrow.MeshGateway, whose production
// implementation verifies the peer as a same-owner mesh node (stable device id
// and owner id vouched by the coordination server) and pins its gateway
// certificate before a byte is sent. There is no URL, token or header option,
// so nothing can steer a call to a foreign, shared-org or hosted endpoint. When
// no eligible peer exists the caller returns ErrNoPeer and tries nothing else.
//
// # Lowest priority
//
// Every request is marked serviceborrow.PriorityBatch. A serving gateway sheds
// batch work while anything else is in flight (429 + Retry-After +
// HeaderQueueDepth). On a busy answer the caller remembers that peer as
// recently busy, drops it from its cache and tries the next eligible peer at
// once, so one loaded node never holds the call while another sits idle. It
// backs off exponentially with jitter, up to MaxBackoff and MaxAttempts, only
// when every eligible peer answers busy. It honours its context deadline (a
// typed *TimeoutError) and cancellation, runs at most MaxInFlight calls at
// once, and paces its next call when a successful response reports a deep
// queue.
//
// # Failure isolation
//
// A peer that fails (connect error, transport error, 5xx other than a busy
// signal) is cooled down for PeerCooldown and the call moves to the next
// eligible peer at once, without sleeping; a down peer never burns the
// caller's deadline.
//
// # Body-free
//
// Neither logs nor errors carry request or response bodies: only operation,
// attempt, peer node name, status and byte counts. The caller emits no usage
// record of its own; same-owner calls are not billed.
//
// This package is standalone (no internal/network import): cmd injects the
// mesh transport, the peer lister and model discovery, so it builds and is
// tested on every OS, with no dependency on the Linux-only local socket.
package peercompute

import (
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/mesh"
	"github.com/aceteam-ai/citadel-cli/internal/serviceborrow"
)

// Typed errors. Callers branch with errors.Is.
var (
	// ErrNoPeer means no verified same-owner peer currently offers a matching
	// service. Nothing else (no hosted or central endpoint) is attempted.
	ErrNoPeer = errors.New("peercompute: no eligible same-owner peer")
	// ErrBusy means every eligible peer stayed busy for every attempt and
	// MaxAttempts ran out before the deadline did.
	ErrBusy = errors.New("peercompute: peer stayed busy for every attempt")
	// ErrPeerFailed means the last attempt failed on the peer side (transport
	// error or a non-busy 5xx) and MaxAttempts ran out.
	ErrPeerFailed = errors.New("peercompute: peer failed")
	// ErrTimeout is matched by *TimeoutError (which also matches
	// context.DeadlineExceeded).
	ErrTimeout = errors.New("peercompute: deadline reached")
	// ErrBadResponse means a peer answered 2xx with a body that does not match
	// what was asked (wrong vector count or dimension, wrong model, no choice).
	ErrBadResponse = errors.New("peercompute: peer returned an unusable response")
	// ErrRequest means the peer refused the request itself (a 4xx other than
	// 429). Retrying the same request would not help.
	ErrRequest = errors.New("peercompute: peer refused the request")
)

// TimeoutError is returned when the context deadline is reached, or would be
// reached before the next back-off ends.
type TimeoutError struct {
	Op         string
	Attempts   int
	LastStatus int
}

func (e *TimeoutError) Error() string {
	return fmt.Sprintf("peercompute: %s: deadline reached after %d attempt(s), last status %d", e.Op, e.Attempts, e.LastStatus)
}

// Is matches ErrTimeout and context.DeadlineExceeded.
func (e *TimeoutError) Is(target error) bool {
	return target == ErrTimeout || target == context.DeadlineExceeded
}

// Defaults for zero Options fields.
const (
	DefaultBaseBackoff     = 500 * time.Millisecond
	DefaultMaxBackoff      = 30 * time.Second
	DefaultMaxAttempts     = 8
	DefaultMaxInFlight     = 1
	DefaultMaxEmbedBatch   = 32
	DefaultQueueDepthPause = 1
	DefaultPeerCooldown    = 30 * time.Second
	DefaultConnectTimeout  = 15 * time.Second
	DefaultPeerCacheTTL    = 60 * time.Second
	// DefaultAttemptTimeout bounds one request to a peer. It sits above the
	// serving gateway's 120s write timeout, so a peer that has not answered by
	// then is not working on the call.
	DefaultAttemptTimeout = 150 * time.Second

	// busyHold is how long a peer that answered busy is passed over for a peer
	// that has not. It is shorter than PeerCooldown: a busy peer is healthy, and
	// it is retried once every eligible peer has answered busy.
	busyHold = 10 * time.Second

	// maxChatRequestBytes matches the serving gateway's chat body bound; a
	// larger body would be cut there, so it is refused here.
	maxChatRequestBytes = 8 << 20
	// maxEmbedRequestBytes matches the serving gateway's borrow body bound.
	maxEmbedRequestBytes = 64 << 20
	// maxChatResponseBytes bounds a chat response body.
	maxChatResponseBytes = 8 << 20
)

// Options configures a Caller. Gateway is required; Peers is required for
// Embed and ChatModels for Chat.
type Options struct {
	// Gateway connects to a verified same-owner peer's gateway. Production:
	// serviceborrow.NewMeshGateway.
	Gateway serviceborrow.MeshGateway
	// Peers lists candidate peer mesh IPs for embedding (production: the
	// online mesh peers, self excluded). Each is verified by Gateway.Connect and
	// must advertise a matching embedding service.
	Peers func(ctx context.Context) ([]string, error)
	// ChatModels lists the models peers advertise (production: mesh.Discover).
	ChatModels func(ctx context.Context) ([]mesh.ServedModel, error)

	// EmbedModel, EmbedDtype and EmbedDim are the vector space the caller's
	// index uses. All three are required for Embed: a peer that does not
	// advertise exactly this space is not eligible.
	EmbedModel string
	EmbedDtype string
	EmbedDim   int
	// ChatModel is the model to ask for. Empty means any advertised model
	// (the first in model, then address order).
	ChatModel string

	BaseBackoff time.Duration
	MaxBackoff  time.Duration
	MaxAttempts int
	// MaxInFlight caps concurrent calls through this Caller.
	MaxInFlight int
	// MaxEmbedBatch caps texts per embedding request; Embed splits larger
	// inputs.
	MaxEmbedBatch int
	// QueueDepthPause is the HeaderQueueDepth at or above which a successful
	// response makes the caller wait one back-off before its next call.
	QueueDepthPause int
	PeerCooldown    time.Duration
	ConnectTimeout  time.Duration
	PeerCacheTTL    time.Duration
	// AttemptTimeout bounds one request to a peer. A peer that accepts and
	// never answers is treated as failed (cooled down, next peer), so it can
	// neither hold the in-flight slot nor burn the caller's deadline.
	AttemptTimeout time.Duration

	// Logf, when set, receives body-free diagnostic lines.
	Logf func(format string, args ...any)

	// Test seams.
	now    func() time.Time
	sleep  func(ctx context.Context, d time.Duration) error
	jitter func() float64
}

// Metrics is a snapshot of the Caller's counters. Counts and byte totals only.
type Metrics struct {
	Calls         int64 // Embed chunks and Chat calls started
	Successes     int64
	Attempts      int64 // requests sent to a peer
	Busy          int64 // busy responses (429, 503) that caused a back-off
	Paced         int64 // waits caused by a deep queue on a successful response
	PeerFailures  int64 // peer-side failures that cooled a peer down
	PeersRefused  int64 // candidates refused at selection (unverified, mismatch)
	NoPeer        int64
	Timeouts      int64
	Canceled      int64
	BytesSent     int64
	BytesReceived int64
}

type counters struct {
	calls, successes, attempts, busy, paced, peerFailures, peersRefused atomic.Int64
	noPeer, timeouts, canceled, bytesSent, bytesReceived                atomic.Int64
}

// Caller runs batch-class embedding and chat calls on same-owner peers. Safe
// for concurrent use.
type Caller struct {
	o      Options
	sem    chan struct{}
	jobPfx string
	seq    atomic.Int64
	m      counters

	mu        sync.Mutex
	cooldown  map[string]time.Time // mesh IP -> not before
	busy      map[string]time.Time // mesh IP -> recently answered busy until
	cached    map[string]cachedPeer
	notBefore time.Time // pacing after a deep-queue response
}

type cachedPeer struct {
	conn    *serviceborrow.PeerConn
	model   string
	expires time.Time
}

// New builds a Caller.
func New(o Options) (*Caller, error) {
	if o.Gateway == nil {
		return nil, errors.New("peercompute: Gateway is required")
	}
	if o.BaseBackoff <= 0 {
		o.BaseBackoff = DefaultBaseBackoff
	}
	if o.MaxBackoff <= 0 {
		o.MaxBackoff = DefaultMaxBackoff
	}
	if o.BaseBackoff > o.MaxBackoff {
		o.BaseBackoff = o.MaxBackoff
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = DefaultMaxAttempts
	}
	if o.MaxInFlight <= 0 {
		o.MaxInFlight = DefaultMaxInFlight
	}
	if o.MaxEmbedBatch <= 0 {
		o.MaxEmbedBatch = DefaultMaxEmbedBatch
	}
	if o.QueueDepthPause <= 0 {
		o.QueueDepthPause = DefaultQueueDepthPause
	}
	if o.PeerCooldown <= 0 {
		o.PeerCooldown = DefaultPeerCooldown
	}
	if o.ConnectTimeout <= 0 {
		o.ConnectTimeout = DefaultConnectTimeout
	}
	if o.PeerCacheTTL <= 0 {
		o.PeerCacheTTL = DefaultPeerCacheTTL
	}
	if o.AttemptTimeout <= 0 {
		o.AttemptTimeout = DefaultAttemptTimeout
	}
	if o.now == nil {
		o.now = time.Now
	}
	if o.sleep == nil {
		o.sleep = sleepCtx
	}
	if o.jitter == nil {
		o.jitter = rand.Float64
	}
	var b [6]byte
	if _, err := crand.Read(b[:]); err != nil {
		return nil, fmt.Errorf("peercompute: job id prefix: %w", err)
	}
	return &Caller{
		o:        o,
		sem:      make(chan struct{}, o.MaxInFlight),
		jobPfx:   "peercompute-" + hex.EncodeToString(b[:]),
		cooldown: map[string]time.Time{},
		busy:     map[string]time.Time{},
		cached:   map[string]cachedPeer{},
	}, nil
}

// Metrics returns a snapshot of the counters.
func (c *Caller) Metrics() Metrics {
	return Metrics{
		Calls:         c.m.calls.Load(),
		Successes:     c.m.successes.Load(),
		Attempts:      c.m.attempts.Load(),
		Busy:          c.m.busy.Load(),
		Paced:         c.m.paced.Load(),
		PeerFailures:  c.m.peerFailures.Load(),
		PeersRefused:  c.m.peersRefused.Load(),
		NoPeer:        c.m.noPeer.Load(),
		Timeouts:      c.m.timeouts.Load(),
		Canceled:      c.m.canceled.Load(),
		BytesSent:     c.m.bytesSent.Load(),
		BytesReceived: c.m.bytesReceived.Load(),
	}
}

func (c *Caller) logf(format string, args ...any) {
	if c.o.Logf != nil {
		c.o.Logf(format, args...)
	}
}

// outcome classes one attempt.
type outcome int

const (
	outOK       outcome = iota
	outBusy             // 429/503: pass the peer over, try another; back off only when all are busy
	outPeerFail         // transport error or other 5xx: cool the peer down
	outFatal            // the request itself is wrong: stop
)

// attemptResult is what one attempt reports back to the retry loop.
type attemptResult struct {
	class      outcome
	status     int
	retryAfter time.Duration
	queueDepth int
	err        error
}

// peerPick is the peer one attempt goes to. allBusy means every eligible peer
// has just answered busy and this is the best of them.
type peerPick struct {
	conn    *serviceborrow.PeerConn
	model   string
	allBusy bool
}

// peerPicker returns a verified peer for one attempt.
type peerPicker func(ctx context.Context) (peerPick, error)

// run is the shared retry loop: cap concurrency, pace, pick a peer, send, pass
// a busy peer over for the next eligible one, and back off with jitter only
// when every eligible peer is busy. send must not log or return bodies.
func (c *Caller) run(ctx context.Context, op, cacheKey string, pick peerPicker, send func(ctx context.Context, pc *serviceborrow.PeerConn, model string) attemptResult) error {
	c.m.calls.Add(1)
	if err := c.acquire(ctx, op); err != nil {
		return err
	}
	defer func() { <-c.sem }()

	lastStatus := 0
	lastRetryAfter := time.Duration(0)
	for attempt := 1; ; attempt++ {
		if err := c.waitPace(ctx, op, attempt, lastStatus); err != nil {
			return err
		}
		pr, err := pick(ctx)
		if err != nil {
			if errors.Is(err, ErrNoPeer) {
				c.m.noPeer.Add(1)
			}
			return c.ctxErr(ctx, op, attempt, lastStatus, err)
		}
		if pr.allBusy {
			// No eligible peer is free: back off before retrying one of them
			// rather than failing the call.
			d := c.backoff(attempt, lastRetryAfter)
			c.logf("peercompute: %s attempt %d: every eligible peer busy; backing off %s", op, attempt, d.Round(time.Millisecond))
			if err := c.wait(ctx, op, attempt, lastStatus, d); err != nil {
				return err
			}
		}
		pc, model := pr.conn, pr.model
		c.m.attempts.Add(1)
		actx, cancel := context.WithTimeout(ctx, c.o.AttemptTimeout)
		res := send(actx, pc, model)
		cancel()
		lastStatus = res.status
		if res.class != outOK && ctx.Err() != nil {
			// The call ended because the caller gave up, not because the peer
			// failed: never cool a healthy peer down for that.
			return c.ctxErr(ctx, op, attempt, lastStatus, ctx.Err())
		}
		switch res.class {
		case outOK:
			c.m.successes.Add(1)
			c.clearBusy(pc.MeshIP)
			if res.queueDepth >= c.o.QueueDepthPause {
				c.setPace(c.backoff(1, 0))
			}
			return nil
		case outFatal:
			return res.err
		case outBusy:
			c.m.busy.Add(1)
			c.markBusy(pc.MeshIP, cacheKey)
			lastRetryAfter = res.retryAfter
			c.logf("peercompute: %s attempt %d: peer %s busy (status %d); trying another eligible peer", op, attempt, pc.NodeName, res.status)
		case outPeerFail:
			c.m.peerFailures.Add(1)
			c.coolDown(pc.MeshIP, cacheKey)
			c.logf("peercompute: %s attempt %d: peer %s failed (status %d); cooling down", op, attempt, pc.NodeName, res.status)
		}
		if ctx.Err() != nil {
			return c.ctxErr(ctx, op, attempt, lastStatus, ctx.Err())
		}
		if attempt >= c.o.MaxAttempts {
			if res.class == outBusy {
				return fmt.Errorf("%w (%s, %d attempts, last status %d)", ErrBusy, op, attempt, res.status)
			}
			return fmt.Errorf("%w (%s, %d attempts, last status %d)", ErrPeerFailed, op, attempt, res.status)
		}
		// A failed peer is cooled down and a busy one is passed over: the next
		// pick moves to another eligible peer at once, or reports allBusy and
		// backs off first when there is none.
	}
}

// acquire takes an in-flight slot or returns on cancellation.
func (c *Caller) acquire(ctx context.Context, op string) error {
	select {
	case c.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return c.ctxErr(ctx, op, 0, 0, ctx.Err())
	}
}

// backoff is exponential with jitter, floored at Retry-After and capped at
// MaxBackoff. The result lies in [lo, hi] where lo is half the exponential
// delay (or Retry-After when larger) and hi is 1.5 x lo (or the exponential
// delay when larger), both capped.
func (c *Caller) backoff(attempt int, retryAfter time.Duration) time.Duration {
	exp := c.o.MaxBackoff
	if shift := attempt - 1; shift < 30 {
		if d := c.o.BaseBackoff << shift; d > 0 && d < exp {
			exp = d
		}
	}
	lo := exp / 2
	if retryAfter > lo {
		lo = retryAfter
	}
	if lo > c.o.MaxBackoff {
		lo = c.o.MaxBackoff
	}
	hi := lo + lo/2
	if exp > hi {
		hi = exp
	}
	if hi > c.o.MaxBackoff {
		hi = c.o.MaxBackoff
	}
	return lo + time.Duration(c.o.jitter()*float64(hi-lo))
}

// wait sleeps for d unless the deadline would pass first (typed timeout at
// once) or the context ends.
func (c *Caller) wait(ctx context.Context, op string, attempt, lastStatus int, d time.Duration) error {
	if dl, ok := ctx.Deadline(); ok && c.o.now().Add(d).After(dl) {
		c.m.timeouts.Add(1)
		return &TimeoutError{Op: op, Attempts: attempt, LastStatus: lastStatus}
	}
	if err := c.o.sleep(ctx, d); err != nil {
		return c.ctxErr(ctx, op, attempt, lastStatus, err)
	}
	return nil
}

// waitPace honours the pause set by a deep-queue response.
func (c *Caller) waitPace(ctx context.Context, op string, attempt, lastStatus int) error {
	c.mu.Lock()
	d := c.notBefore.Sub(c.o.now())
	c.mu.Unlock()
	if d <= 0 {
		return nil
	}
	c.m.paced.Add(1)
	return c.wait(ctx, op, attempt, lastStatus, d)
}

func (c *Caller) setPace(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t := c.o.now().Add(d); t.After(c.notBefore) {
		c.notBefore = t
	}
}

// ctxErr maps a context ending to the typed result: a deadline becomes a
// *TimeoutError, a cancellation stays context.Canceled. Other errors pass
// through.
func (c *Caller) ctxErr(ctx context.Context, op string, attempt, lastStatus int, err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded):
		c.m.timeouts.Add(1)
		return &TimeoutError{Op: op, Attempts: attempt, LastStatus: lastStatus}
	case errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled):
		c.m.canceled.Add(1)
		return context.Canceled
	}
	return err
}

func (c *Caller) coolDown(ip, cacheKey string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cooldown[ip] = c.o.now().Add(c.o.PeerCooldown)
	if cp, ok := c.cached[cacheKey]; ok && cp.conn.MeshIP == ip {
		delete(c.cached, cacheKey)
	}
}

// markBusy remembers a peer that answered busy and drops it from the cache, so
// the next pick prefers another eligible peer. This is not a failure cool-down:
// a busy peer is healthy and is retried, after a back-off, when it is the best
// remaining candidate.
func (c *Caller) markBusy(ip, cacheKey string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.busy[ip] = c.o.now().Add(busyHold)
	if cp, ok := c.cached[cacheKey]; ok && cp.conn.MeshIP == ip {
		delete(c.cached, cacheKey)
	}
}

// recentlyBusy reports whether ip answered busy within busyHold.
func (c *Caller) recentlyBusy(ip string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	until, ok := c.busy[ip]
	if !ok {
		return false
	}
	if c.o.now().Before(until) {
		return true
	}
	delete(c.busy, ip)
	return false
}

// clearBusy forgets a recent busy answer: the peer has served a call since.
func (c *Caller) clearBusy(ip string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.busy, ip)
}

// preferFresh puts candidates whose peer has not just answered busy first, and
// reports whether every candidate is recently busy.
func preferFresh[T any](cands []T, ip func(T) string, isBusy func(string) bool) ([]T, bool) {
	fresh := make([]T, 0, len(cands))
	var busy []T
	for _, cand := range cands {
		if isBusy(ip(cand)) {
			busy = append(busy, cand)
			continue
		}
		fresh = append(fresh, cand)
	}
	return append(fresh, busy...), len(fresh) == 0 && len(busy) > 0
}

func (c *Caller) coolingDown(ip string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	until, ok := c.cooldown[ip]
	if !ok {
		return false
	}
	if c.o.now().Before(until) {
		return true
	}
	delete(c.cooldown, ip)
	return false
}

func (c *Caller) cachedPeer(key string) (cachedPeer, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp, ok := c.cached[key]
	if !ok || !c.o.now().Before(cp.expires) {
		delete(c.cached, key)
		return cachedPeer{}, false
	}
	return cp, true
}

func (c *Caller) cachePeer(key string, pc *serviceborrow.PeerConn, model string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cached[key] = cachedPeer{conn: pc, model: model, expires: c.o.now().Add(c.o.PeerCacheTTL)}
}

// connect verifies and connects to ip with a bounded timeout. A connection
// without a verified stable and owner id is refused even if a custom gateway
// returned one.
func (c *Caller) connect(ctx context.Context, ip string) (*serviceborrow.PeerConn, error) {
	cctx, cancel := context.WithTimeout(ctx, c.o.ConnectTimeout)
	defer cancel()
	pc, err := c.o.Gateway.Connect(cctx, ip)
	if err != nil {
		return nil, err
	}
	if pc == nil || pc.HTTP == nil || pc.StableID == "" || pc.OwnerID == "" {
		return nil, errors.New("peercompute: peer connection has no verified identity")
	}
	return pc, nil
}

func (c *Caller) jobID() string {
	return serviceborrow.MintJobID(c.jobPfx, int(c.seq.Add(1)))
}

// classifyStatus maps a non-2xx status to an outcome. A 404 means the peer no
// longer serves the service or model it advertised (unloaded, serving turned
// off), so it is a peer failure: cool it down and move on.
func classifyStatus(status int) outcome {
	switch {
	case status == 429 || status == 503:
		return outBusy
	case status >= 500 || status == 404:
		return outPeerFail
	default:
		return outFatal
	}
}

// parseRetryAfter reads a Retry-After seconds value; anything else is zero.
func parseRetryAfter(v string) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n <= 0 {
		return 0
	}
	if n > 3600 {
		n = 3600
	}
	return time.Duration(n) * time.Second
}

func parseQueueDepth(v string) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// sortCandidates orders chat candidates deterministically.
func sortCandidates(ms []mesh.ServedModel) {
	sort.SliceStable(ms, func(i, j int) bool {
		if ms[i].Model != ms[j].Model {
			return ms[i].Model < ms[j].Model
		}
		return ms[i].IP < ms[j].IP
	})
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
