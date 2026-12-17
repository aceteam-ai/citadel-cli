// internal/network/meshheal.go
// Self-healing for a stuck tsnet control/map session (issue #1497).
//
// A node can keep reporting Running/online from its local state machine while
// its coordination-server session is gone. Until a restart it never re-dials,
// so peers see it offline and `citadel status` keeps saying ONLINE. The healer
// samples the live backend, records a cross-process marker, and after a short
// stale window re-dials the control client without changing credentials.
package network

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"sync/atomic"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/ipn/ipnstate"
)

// MeshHealBackend is the subset of Backend the healer needs. *NetworkServer
// satisfies it directly.
type MeshHealBackend interface {
	BackendStatus(ctx context.Context) (*ipnstate.Status, error)
	Redial(ctx context.Context) error
	Reauth(ctx context.Context, authKey string) error
}

// meshHealTryBackend is implemented by backends that can refuse to start while
// another start is already in flight. The healer cannot use a plain Redial:
// the TUN backend's LocalBackend.Start takes no context, so waiting for it
// behind startMu would make one tick unbounded.
//
// launched reports whether the backend's Start was actually invoked. A context
// error with launched=false means nothing was tried; with launched=true the
// Start ran past the deadline and may still be running in the background.
type meshHealTryBackend interface {
	TryRedial(ctx context.Context) (launched bool, err error)
	TryReauth(ctx context.Context, authKey string) (launched bool, err error)
}

// MeshHealerConfig configures a MeshHealer. Zero values pick the production
// defaults; tests inject clocks, short timeouts, and observability hooks.
type MeshHealerConfig struct {
	// Dir is the machine-convergent node config directory that receives the
	// marker read by `citadel status`.
	Dir string

	// Backend is the live mesh transport. Required unless Observe is set.
	Backend MeshHealBackend

	// Observe overrides Backend.Status. Test seam for a local API call that
	// blocks or returns a synthetic status.
	Observe func(ctx context.Context) (*ipnstate.Status, error)

	// PlatformHealthy gates recovery attempts. Redial and Reauth are only
	// attempted while this returns true, so a control-plane outage does not
	// make the node burn authkeys or hammer a dead API. Nil means "always
	// healthy".
	PlatformHealthy func(ctx context.Context) bool

	// Reauth fetches a fresh authkey from the platform. It is called only if
	// a status sample after Redial reports NeedsLogin or an expired key. It is
	// called at most once per unhealthy streak, and never on the ordinary
	// stale-session path. Nil disables the credential fallback.
	Reauth func(ctx context.Context) (string, error)

	// Jitter returns a value in [0, max). It is subtracted from the retry
	// interval so nodes that lost the same control plane do not redial in
	// lockstep; max is at least two MeshHealCheckIntervals, so a 1m or 2m
	// retry can land on a different tick. Nil uses the default random jitter.
	Jitter func(max time.Duration) time.Duration

	// Now is the clock used for the marker and backoff. Nil means time.Now.
	Now func() time.Time

	// CheckInterval is the sampling interval. Nil/zero means
	// MeshHealCheckInterval.
	CheckInterval time.Duration

	// TickTimeout bounds all backend calls made by one Tick. Nil/zero means
	// meshHealTickTimeout.
	TickTimeout time.Duration

	// Logf receives recovery decisions. Nil is a no-op.
	Logf func(format string, args ...any)
}

// MeshHealer samples one mesh session and re-dials it when it stays unhealthy.
// It is safe to drive synchronously (tests) or through Run/StartMeshHealer.
type MeshHealer struct {
	cfg           MeshHealerConfig
	checkInterval time.Duration
	tickTimeout   time.Duration
	now           func() time.Time
	logf          func(format string, args ...any)
	jitter        func(max time.Duration) time.Duration

	unhealthyFrom      time.Time
	lastMapUpdate      time.Time
	retryInterval      time.Duration
	retryWait          time.Duration
	lastAttempt        time.Time
	reauthPendingUntil time.Time

	// mintedThisStreak is set once Reauth has been asked for an authkey in
	// the current unhealthy streak. Only a healthy sample clears it, so a
	// Start that keeps failing cannot leave a trail of unused authkeys.
	mintedThisStreak bool

	// Counters are test/diagnostic only.
	redials int
	reauths int

	// stopping is set by Stop. Once set, Tick records no marker and makes no
	// recovery call, even if a backend call returns late.
	stopping atomic.Bool
	cancel   context.CancelFunc
	done     chan struct{}
}

// NewMeshHealer builds a healer. It performs no I/O until Tick or Run.
func NewMeshHealer(cfg MeshHealerConfig) *MeshHealer {
	h := &MeshHealer{cfg: cfg}
	h.checkInterval = cfg.CheckInterval
	if h.checkInterval <= 0 {
		h.checkInterval = MeshHealCheckInterval
	}
	h.tickTimeout = cfg.TickTimeout
	if h.tickTimeout <= 0 {
		h.tickTimeout = meshHealTickTimeout
	}
	h.now = cfg.Now
	if h.now == nil {
		h.now = time.Now
	}
	h.logf = cfg.Logf
	if h.logf == nil {
		h.logf = func(string, ...any) {}
	}
	h.jitter = cfg.Jitter
	if h.jitter == nil {
		h.jitter = defaultMeshHealJitter
	}
	return h
}

// defaultMeshHealJitter returns a random value in [0, max).
func defaultMeshHealJitter(max time.Duration) time.Duration {
	if max <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(max)))
}

// StartMeshHealer launches the healer loop and returns it. It stops with ctx
// or Stop.
func StartMeshHealer(ctx context.Context, cfg MeshHealerConfig) *MeshHealer {
	h := NewMeshHealer(cfg)
	runCtx, cancel := context.WithCancel(ctx)
	h.cancel = cancel
	h.done = make(chan struct{})
	go func() {
		defer close(h.done)
		h.Run(runCtx)
	}()
	return h
}

// Stop ends a healer started with StartMeshHealer and waits for its loop to
// exit. After Stop returns, the healer writes no marker and makes no recovery
// call. The wait is bounded by meshHealStopWait because the TUN backend's
// Start takes no context and can outlive a cancel; it reports whether the
// loop exited in time. Stop is safe on a nil healer and may be called twice.
func (h *MeshHealer) Stop() bool {
	if h == nil {
		return true
	}
	h.stopping.Store(true)
	if h.cancel == nil {
		return true
	}
	h.cancel()
	select {
	case <-h.done:
		return true
	case <-time.After(meshHealStopWait):
		h.logf("mesh healer: loop still in a backend call %s after stop", meshHealStopWait)
		return false
	}
}

// stopped reports whether the healer must not act any more: Stop was called or
// the loop's context is done.
func (h *MeshHealer) stopped(ctx context.Context) bool {
	return h.stopping.Load() || ctx.Err() != nil
}

// Run samples immediately and then every check interval until ctx is done.
func (h *MeshHealer) Run(ctx context.Context) {
	ticker := time.NewTicker(h.checkInterval)
	defer ticker.Stop()

	h.Tick(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if ctx.Err() != nil {
				return
			}
			h.Tick(ctx)
		}
	}
}

// Tick makes one bounded observation, records the marker, and attempts a
// re-dial if the session has been unhealthy for the full stale window. Every
// backend call runs under one TickTimeout context.
func (h *MeshHealer) Tick(ctx context.Context) {
	tickCtx, cancel := context.WithTimeout(ctx, h.tickTimeout)
	defer cancel()

	status, statusErr := h.status(tickCtx)
	if h.stopped(ctx) {
		// A status call that ended because the healer is stopping says
		// nothing about the session; record nothing.
		return
	}
	now := h.now()
	observed := statusErr == nil && status != nil
	healthy := observed && meshSessionHealthy(status, nil)

	if healthy {
		// A healthy sample resets both the outage window and the retry
		// backoff, so the next outage must earn a fresh stale window.
		h.unhealthyFrom = time.Time{}
		h.lastMapUpdate = now
		h.retryInterval = 0
		h.retryWait = 0
		h.lastAttempt = time.Time{}
		h.reauthPendingUntil = time.Time{}
		h.mintedThisStreak = false
	} else if observed {
		if h.unhealthyFrom.IsZero() {
			h.unhealthyFrom = now
		}
	}
	// An unavailable status sample is not proof that the session is stuck.
	// Keep whatever streak we already had, but do not start a new one and do
	// not re-dial on ignorance alone.

	// A backward clock step leaves the in-memory timestamps in the future.
	// Drop a map update we cannot substantiate and restart the streak's clock
	// rather than letting a future timestamp keep a dead worker looking
	// connected (or suppress recovery until the clock catches up).
	if !h.lastMapUpdate.IsZero() && h.lastMapUpdate.Sub(now) > meshSessionMarkerClockSkew {
		h.lastMapUpdate = time.Time{}
	}
	if !h.unhealthyFrom.IsZero() && h.unhealthyFrom.Sub(now) > meshSessionMarkerClockSkew {
		h.unhealthyFrom = now
	}

	marker := MeshSessionMarker{
		LastCheckAt:       now,
		LastMapUpdateAt:   h.lastMapUpdate,
		UnhealthyFrom:     h.unhealthyFrom,
		BackendState:      meshBackendState(status),
		StatusUnavailable: !observed,
	}
	if h.cfg.Dir != "" {
		if err := RecordMeshSessionObservation(h.cfg.Dir, marker); err != nil {
			h.logf("mesh healer: record session marker: %v", err)
		}
	}

	if !healthy && observed {
		h.recover(tickCtx, now, status, statusErr)
	}
}

func (h *MeshHealer) status(ctx context.Context) (*ipnstate.Status, error) {
	if h.cfg.Observe != nil {
		return h.cfg.Observe(ctx)
	}
	if h.cfg.Backend == nil {
		return nil, fmt.Errorf("mesh healer has no backend")
	}
	return h.cfg.Backend.BackendStatus(ctx)
}

// recover re-dials a stale session. The order is deliberate: Redial uses the
// existing node key and prefs and mints nothing. Only if a status sample after
// Redial reports NeedsLogin or an expired key do we fetch and apply a fresh
// authkey. LocalBackend.Start does not error on NeedsLogin; it parks the
// backend there, so the status must be checked after Redial rather than
// inferred from its error.
//
// Two limits keep the fallback from minting keys that can never be used: at
// most one authkey per unhealthy streak, and none when Redial was refused for
// lack of permission (for example a read-only LocalAPI connection), since
// Reauth goes through the same Start call and would be refused too.
func (h *MeshHealer) recover(ctx context.Context, now time.Time, before *ipnstate.Status, beforeErr error) {
	if h.cfg.Backend == nil || h.unhealthyFrom.IsZero() {
		return
	}
	if now.Sub(h.unhealthyFrom) < meshHealStaleAfter {
		return
	}
	if h.cfg.PlatformHealthy != nil && !h.cfg.PlatformHealthy(ctx) {
		return
	}
	if !h.lastAttempt.IsZero() && now.Sub(h.lastAttempt) < h.retryWait {
		return
	}
	if h.reauthLoginPending(now) {
		h.logf("mesh healer: waiting for the in-flight authkey login before re-dialing")
		return
	}

	launched, redialErr := h.redial(ctx)
	if h.stopping.Load() {
		return
	}
	// A refused Redial made no attempt: another Start is already running, an
	// authkey login is still settling, or the tick deadline passed before
	// Start was invoked. Do not treat that as proof of a login problem,
	// consume the streak's one authkey, or reset the retry clock. A Start
	// that was launched and then outlived the deadline is a real attempt and
	// falls through so the backoff advances; otherwise a Redial that keeps
	// timing out would be retried on every tick.
	if errors.Is(redialErr, errMeshStartBusy) ||
		errors.Is(redialErr, errMeshReauthPending) ||
		(!launched && meshHealContextErr(redialErr)) {
		h.logf("mesh healer: redial postponed: %v", redialErr)
		return
	}
	// A launched Start that outlived the deadline may still be running, and
	// this tick's context is done, so nothing below could be applied. Skip
	// the credential fallback rather than mint a key that cannot be used.
	redialTimedOut := meshHealContextErr(redialErr)
	h.lastAttempt = now
	h.redials++

	// Re-observe: Redial's error does not tell us whether the node key is
	// merely stale (still Running) or genuinely needs a login, and a
	// successful Start can still leave the backend parked in NeedsLogin. A
	// still-Running session is stale, not logged out, and must not consume an
	// authkey.
	status, statusErr := h.status(ctx)
	if status == nil {
		status, statusErr = before, beforeErr
	}
	switch {
	case h.cfg.Reauth == nil:
		// Credential fallback disabled.
	case redialTimedOut:
		// Start is still running in the background; retry after the backoff.
	case redialErr != nil && meshRedialAccessDenied(redialErr):
		h.logf("mesh healer: redial was refused for lack of permission; not fetching an authkey")
	case h.mintedThisStreak:
		// One authkey per unhealthy streak; wait for a healthy sample.
	case meshNeedsCredential(status, statusErr, now):
		h.mintedThisStreak = true
		key, fetchErr := h.cfg.Reauth(ctx)
		if fetchErr != nil {
			h.logf("mesh healer: fetch fresh authkey: %v", fetchErr)
		} else if key != "" {
			reauthLaunched, reauthErr := h.reauth(ctx, key)
			switch {
			case errors.Is(reauthErr, errMeshStartBusy) ||
				(!reauthLaunched && meshHealContextErr(reauthErr)):
				// The fetched key was never applied (another Start was in
				// flight, or the deadline passed first), so do not spend the
				// streak's one-authkey budget or count an authkey login.
				h.mintedThisStreak = false
				h.logf("mesh healer: reauth postponed: %v", reauthErr)
			case reauthErr == nil:
				// Start may return before the authkey login has finished. A
				// Redial in that window would restart the control client and
				// discard it, so hold off until the login has had a chance.
				h.reauths++
				h.reauthPendingUntil = now.Add(meshHealReauthGrace)
			case meshHealContextErr(reauthErr):
				// The backend Start may still be running in the background;
				// hold off re-dialing rather than discard the login.
				h.reauths++
				h.reauthPendingUntil = now.Add(meshHealReauthGrace)
				h.logf("mesh healer: reauth still running: %v", reauthErr)
			default:
				h.reauths++
				h.logf("mesh healer: reauth failed: %v", reauthErr)
			}
		}
	}

	if redialErr != nil {
		h.logf("mesh healer: redial failed: %v", redialErr)
	} else {
		h.logf("mesh healer: re-dialed control session")
	}

	if h.retryInterval == 0 {
		h.retryInterval = meshHealRetryBase
	} else {
		h.retryInterval = min(2*h.retryInterval, meshHealRetryMax)
	}
	// Spread nodes that lost the same control plane with subtractive equal
	// jitter: each node draws up to half its interval (but at least two check
	// intervals) and subtracts it, so a 1m retry lands on the 30s or 60s tick
	// and a 2m retry on the 90s or 120s tick. Applied at the 15m cap it
	// spreads the last step across its 30s ticks (8m to 15m) instead of
	// every node re-dialing on the same boundary. The wait never drops below
	// one check interval.
	spread := max(h.retryInterval/2, 2*MeshHealCheckInterval)
	h.retryWait = max(h.retryInterval-h.jitter(spread), MeshHealCheckInterval)
}

// redial and reauth prefer the backend's non-blocking variant so one Tick
// cannot wait behind, or start a second, in-flight Start. Both report whether
// the backend's Start was invoked; see meshHealTryBackend.
func (h *MeshHealer) redial(ctx context.Context) (bool, error) {
	if b, ok := h.cfg.Backend.(meshHealTryBackend); ok {
		return b.TryRedial(ctx)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	err := h.cfg.Backend.Redial(ctx)
	return !errors.Is(err, errMeshReauthPending), err
}

func (h *MeshHealer) reauth(ctx context.Context, authKey string) (bool, error) {
	if b, ok := h.cfg.Backend.(meshHealTryBackend); ok {
		return b.TryReauth(ctx, authKey)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return true, h.cfg.Backend.Reauth(ctx, authKey)
}

// meshHealContextErr reports whether err comes from the tick's context ending.
func meshHealContextErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// reauthLoginPending reports whether the authkey login applied by a previous
// Reauth may still be in flight. Once the grace period passes, a still-
// unhealthy session is no longer treated as in-flight.
func (h *MeshHealer) reauthLoginPending(now time.Time) bool {
	if h.reauthPendingUntil.IsZero() {
		return false
	}
	if now.Before(h.reauthPendingUntil) {
		return true
	}
	h.reauthPendingUntil = time.Time{}
	return false
}

func meshSessionHealthy(status *ipnstate.Status, err error) bool {
	if err != nil || status == nil {
		return false
	}
	return status.BackendState == "Running" && status.Self != nil && status.Self.Online
}

func meshBackendState(status *ipnstate.Status) string {
	if status == nil {
		return ""
	}
	return status.BackendState
}

// meshNeedsCredential reports whether the backend explicitly needs a login or
// an expired key, which are the only cases where minting an authkey is
// justified. A still-Running session after a failed Redial is stale, not
// logged out, and must not consume an authkey.
func meshNeedsCredential(status *ipnstate.Status, err error, now time.Time) bool {
	if status != nil {
		if status.BackendState == "NeedsLogin" {
			return true
		}
		if status.Self != nil {
			if status.Self.Expired {
				return true
			}
			if status.Self.KeyExpiry != nil && !now.Before(*status.Self.KeyExpiry) {
				return true
			}
		}
	}
	return false
}

// meshRedialAccessDenied reports whether Redial was refused for lack of
// permission: a LocalAPI 403 (for example a read-only connection to a daemon
// this process does not operate) or an OS permission error on its socket.
// Reauth would be refused the same way, so no authkey may be fetched. This
// check can only withhold a credential, never cause one to be fetched.
func meshRedialAccessDenied(err error) bool {
	return local.IsAccessDeniedError(err) || errors.Is(err, os.ErrPermission)
}
