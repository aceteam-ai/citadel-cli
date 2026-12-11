// internal/update/autoupdater.go
// Opt-in periodic self-update for the long-lived Citadel agent.
//
// The AutoUpdater runs as a background goroutine launched by a worker owner.
// Enabled is checked on every tick before it checks GitHub Releases,
// and if one is found it downloads + checksum-verifies the binary, waits for
// an idle moment (no in-flight jobs), atomically swaps the running binary, and
// restarts the process so the new node-side capabilities take effect.
//
// Design notes:
//   - Reuses the existing Client (CheckForUpdate / DownloadAndVerify) and
//     ApplyUpdate / Rollback machinery so the release-asset naming and checksum
//     contract is preserved.
//   - The owning command supplies an effective, default-off install policy;
//     the notify-only startup check does not decide whether this loop installs.
//   - Fail-safe: any error is reported via the logger and never panics or kills
//     the agent. In-flight jobs are always drained before the swap.
package update

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultAutoUpdateInterval is how often the auto-updater checks for a
	// newer release when no interval is configured.
	DefaultAutoUpdateInterval = 1 * time.Hour

	// MinAutoUpdateInterval is the floor for the configured interval. The
	// unauthenticated GitHub API allows ~60 requests/hour, so we refuse to
	// poll more often than this to stay well within that budget.
	MinAutoUpdateInterval = 5 * time.Minute
)

// ReleaseChecker abstracts the "is there a newer release?" lookup so the loop
// can be tested without hitting the network. *Client satisfies it.
type ReleaseChecker interface {
	// CheckForUpdate returns a non-nil Release if a strictly newer version is
	// available, or (nil, nil) if already up to date.
	CheckForUpdate() (*Release, error)
	// DownloadAndVerify downloads the release asset for the current platform
	// to destPath and verifies its checksum.
	DownloadAndVerify(release *Release, destPath string) error
}

// AutoUpdaterConfig configures an AutoUpdater.
type AutoUpdaterConfig struct {
	// Checker performs release lookups and downloads. Required.
	Checker ReleaseChecker

	// Interval between checks. Values below MinAutoUpdateInterval are clamped
	// up to the floor. Zero uses DefaultAutoUpdateInterval.
	Interval time.Duration

	// AfterTick is called after a tick has been processed, including a disabled
	// tick. It is an optional synchronization hook for tests.
	AfterTick func()

	// Enabled is consulted at the start of every tick. When it returns false the
	// updater skips that cycle entirely (no release check, no swap), so the
	// switch can be flipped on a *running* agent — e.g. `citadel update
	// enable/disable` (or the web UI) writes the persisted state and the next
	// tick honors it without a restart. If nil, the updater is always enabled.
	Enabled func() bool

	// Policy, when supplied, replaces Enabled and returns the same effective
	// decision plus its source. The owner uses "unknown" for an unreadable
	// file preference, distinct from an intentional opt-out, so a paused
	// corrupt-state notice does not tell opted-out nodes to enable updates.
	Policy func() (enabled bool, source string)

	// ActiveJobs reports the number of in-flight jobs. When it returns 0 the
	// updater considers the node idle and safe to restart. If nil, the node is
	// always considered idle (best-effort).
	ActiveJobs func() int

	// BeginDrain, if set, pauses new job pickup after download and verification.
	// Its release function must undo only this attempt's pause. The updater
	// releases it on every abort and retains it through a successful restart.
	BeginDrain func() (release func())

	// Busy reports work a restart must not interrupt that ActiveJobs cannot
	// see, such as a live co-browse session with a human involved. While it
	// reports busy the updater skips the cycle (recorded as deferred_busy),
	// before downloading and again just before the swap. Nil means never busy.
	Busy func() (busy bool, reason string)

	// MaxDefer bounds how long one target version may be deferred, counted
	// from its first deferral. After it the update proceeds anyway. Zero never
	// forces. Use ResolveMaxDefer for the production value.
	MaxDefer time.Duration

	// IdlePollInterval is how often to re-check ActiveJobs while waiting for
	// the node to drain. Zero uses a sensible default (2s).
	IdlePollInterval time.Duration

	// IdleTimeout bounds how long to wait for in-flight jobs to finish before
	// giving up on this update attempt (the next tick will retry). Zero uses a
	// sensible default (10m). A long-running job should never block the agent
	// from making progress on real work.
	IdleTimeout time.Duration

	// Ticks, IdleTicks, and Now allow deterministic scheduling in tests. Nil
	// channels use real tickers; nil Now uses the wall clock.
	Ticks     <-chan time.Time
	IdleTicks <-chan time.Time
	Now       func() time.Time

	// Apply replaces the running binary with the verified pending binary.
	// Defaults to ApplyUpdate. Overridable for testing.
	Apply func(pendingPath string) error

	// ApplyRelease performs the final locked installed-version recheck and
	// byte-bound commit. Production uses ApplyRelease; Apply remains a legacy
	// unit-test seam.
	ApplyRelease func(context.Context, string, string, string, ApplyIntent) (ApplyResult, error)

	// NewAttempt allocates one private download/extraction directory.
	NewAttempt func() (*UpdateAttempt, error)

	// Restart re-execs / restarts the process onto the new binary.
	// Defaults to RestartProcess. Overridable for testing.
	Restart func() error

	// HomebrewManaged reports whether the running binary is a Homebrew-managed
	// install on macOS, in which case the auto-updater skips the in-place swap
	// (which would corrupt Homebrew's Cellar receipt) and defers to `brew
	// upgrade` (citadel-cli#1043). Defaults to CurrentBinaryIsHomebrewManaged;
	// on Linux/Windows it is always false, so this is a no-op there.
	HomebrewManaged func() bool

	// Capability checks current install authority before allocating/downloading.
	// Apply retains its final lock/identity checks. Injectable for fake fixtures.
	Capability func() SelfUpdateCapability

	// PendingPath is where the downloaded binary is staged.
	// Defaults to GetPendingBinaryPath().
	PendingPath string

	// Log reports progress and errors. Required for visibility; if nil a no-op
	// logger is used.
	Log func(format string, args ...any)

	// Refresh, if set, is invoked whenever the heartbeat auto_update snapshot
	// may have changed: once at Run start (so periodic mode is reported promptly
	// rather than after the first tick), at the top of every tick (to reflect a
	// policy toggle flipped on the running agent), and after every recorded
	// result. It must be cheap and must not block (the cmd layer rebuilds its
	// cached ReportSnapshot from state — no network, no release lookup). A nil
	// Refresh disables heartbeat reporting from this updater (tests leave it nil
	// and assert on state.json directly).
	Refresh func()
}

// AutoUpdater periodically checks for and applies updates.
type AutoUpdater struct {
	cfg              AutoUpdaterConfig
	lastApplyRefusal *SelfUpdateCapability
	deferFirst       time.Time // first deferral of the current busy streak; zero when not busy
	deferLogAt       time.Time
	deferLogReason   string
}

// EnvMaxDefer overrides the maximum busy deferral, in seconds. 0 never forces.
const EnvMaxDefer = "CITADEL_UPDATE_MAX_DEFER_SECONDS"

// DefaultMaxDefer is the busy deferral bound when EnvMaxDefer is unset or invalid.
const DefaultMaxDefer = 12 * time.Hour

// ResolveMaxDefer reads EnvMaxDefer.
func ResolveMaxDefer() time.Duration {
	v := strings.TrimSpace(os.Getenv(EnvMaxDefer))
	if v == "" {
		return DefaultMaxDefer
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return DefaultMaxDefer
	}
	return time.Duration(n) * time.Second
}

// deferForBusy reports whether this cycle must be skipped because the node is
// busy. It records deferred_busy and rate-limits its log line. Once MaxDefer has
// passed since the first deferral for tag, it logs and lets the update proceed.
func (a *AutoUpdater) deferForBusy(tag string) bool {
	if a.cfg.Busy == nil {
		return false
	}
	busy, reason := a.cfg.Busy()
	if !busy {
		a.deferFirst = time.Time{}
		return false
	}
	now := a.cfg.Now()
	// One clock for the whole busy streak, not per release: a new tag must not
	// restart the bound, or an abandoned handoff could defer updates forever.
	if a.deferFirst.IsZero() {
		a.deferFirst = now
	}
	first := a.deferFirst
	if a.cfg.MaxDefer > 0 && now.Sub(first) >= a.cfg.MaxDefer {
		a.cfg.Log("auto-update: deferred %s for %s (%s); proceeding anyway", tag, a.cfg.MaxDefer, reason)
		return false
	}
	if reason != a.deferLogReason || now.Sub(a.deferLogAt) >= time.Hour {
		a.cfg.Log("auto-update: deferring update: %s", reason)
		a.deferLogAt, a.deferLogReason = now, reason
	}
	a.record(ResultDeferredBusy, true, tag)
	return true
}

// ClampInterval applies the updater's interval rules — zero/negative uses
// DefaultAutoUpdateInterval, anything below MinAutoUpdateInterval is raised to
// the floor — so a caller (e.g. the heartbeat report builder, citadel-cli#1134)
// can report the interval the loop will actually use without duplicating the
// rule.
func ClampInterval(d time.Duration) time.Duration {
	if d <= 0 {
		return DefaultAutoUpdateInterval
	}
	if d < MinAutoUpdateInterval {
		return MinAutoUpdateInterval
	}
	return d
}

// NewAutoUpdater constructs an AutoUpdater, applying defaults and clamping the
// interval to the safe floor.
func NewAutoUpdater(cfg AutoUpdaterConfig) *AutoUpdater {
	legacyApplySeam := cfg.Apply != nil
	cfg.Interval = ClampInterval(cfg.Interval)
	if cfg.IdlePollInterval <= 0 {
		cfg.IdlePollInterval = 2 * time.Second
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = 10 * time.Minute
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.ApplyRelease == nil {
		if cfg.Apply != nil {
			cfg.ApplyRelease = func(_ context.Context, candidate, _, fetched string, _ ApplyIntent) (ApplyResult, error) {
				if err := cfg.Apply(candidate); err != nil {
					return ApplyResult{}, err
				}
				return ApplyResult{Disposition: Applied, InstalledAfter: fetched}, nil
			}
		} else {
			cfg.ApplyRelease = ApplyRelease
		}
	}
	if cfg.Restart == nil {
		cfg.Restart = RestartProcess
	}
	if cfg.HomebrewManaged == nil {
		cfg.HomebrewManaged = CurrentBinaryIsHomebrewManaged
	}
	if cfg.Capability == nil {
		cfg.Capability = InspectSelfUpdateCapability
	}
	if cfg.NewAttempt == nil {
		if cfg.PendingPath != "" || legacyApplySeam {
			cfg.NewAttempt = func() (*UpdateAttempt, error) {
				candidate := cfg.PendingPath
				if candidate == "" {
					candidate = GetPendingBinaryPath()
				}
				return &UpdateAttempt{Candidate: candidate}, nil
			}
		} else {
			cfg.NewAttempt = NewUpdateAttempt
		}
	}
	if cfg.Log == nil {
		cfg.Log = func(string, ...any) {}
	}
	return &AutoUpdater{cfg: cfg}
}

// Run blocks until ctx is cancelled, checking for updates on the configured
// interval. It never returns an error: failures are logged and retried on the
// next tick so the agent keeps running regardless.
func (a *AutoUpdater) Run(ctx context.Context) {
	// Disclose the same effective policy the next tick will consult. This
	// startup snapshot is for logging only; ticks still resolve policy afresh.
	enabled, source := true, "default"
	if a.cfg.Policy != nil {
		enabled, source = a.cfg.Policy()
	} else if a.cfg.Enabled != nil {
		enabled, source = a.cfg.Enabled(), "callback"
	}
	if source == "" {
		source = "unspecified"
	}
	if enabled {
		a.cfg.Log("auto-update: enabled (%s), checking every %s", source, a.cfg.Interval)
	} else {
		a.cfg.Log("auto-update: disabled (%s); loop will re-check the policy every %s", source, a.cfg.Interval)
	}
	// Publish the heartbeat snapshot (periodic mode + current policy) promptly,
	// before the first tick fires up to an interval later (citadel-cli#1134).
	a.refresh()
	ticks := a.cfg.Ticks
	if ticks == nil {
		ticker := time.NewTicker(a.cfg.Interval)
		defer ticker.Stop()
		ticks = ticker.C
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			if ctx.Err() != nil {
				return
			}
			func() {
				if a.cfg.AfterTick != nil {
					defer a.cfg.AfterTick()
				}
				// Refresh the snapshot every tick so a policy toggle flipped on the
				// running agent (persisted/env) is reflected even on a cycle that
				// installs nothing (citadel-cli#1134).
				a.refresh()
				// Decide effective policy first. An unreadable file cannot override
				// an explicit flag/env value, but its damage stays visible.
				enabled, source := true, ""
				if a.cfg.Policy != nil {
					enabled, source = a.cfg.Policy()
				} else if a.cfg.Enabled != nil {
					enabled = a.cfg.Enabled()
				}
				if _, corrupt := ReadStateForReport(); corrupt {
					if enabled {
						a.cfg.Log("auto-update: state file unreadable, continuing under explicit policy; repair with 'citadel update enable' or 'citadel update disable'")
					} else if source == "unknown" {
						a.cfg.Log("auto-update: state file unreadable, auto-update paused; repair with 'citadel update enable' or 'citadel update disable'")
					}
				}
				// Re-check the toggle every tick so it can be flipped on a running
				// agent without a restart.
				if !enabled {
					return
				}
				// runOnce never panics; guard anyway so a bug here can never take
				// down the agent.
				func() {
					defer func() {
						if r := recover(); r != nil {
							a.cfg.Log("auto-update: recovered from panic: %v", r)
						}
					}()
					if restarted := a.runOnce(ctx); restarted {
						// RestartProcess only returns on failure; if it somehow
						// returns success we still keep the loop alive.
						a.cfg.Log("auto-update: restart requested")
					}
				}()
			}()
		}
	}
}

// runOnce performs a single check-download-apply-restart cycle.
// It returns true if a restart was attempted (the process is expected to be
// replaced and not return). On any error it logs and returns false so the next
// tick retries.
func (a *AutoUpdater) runOnce(ctx context.Context) (restarted bool) {
	if CurrentBinaryIsDesktopManaged() {
		a.cfg.Log("auto-update: desktop helper is updated with the app")
		// A desktop-managed binary cannot self-swap; no release check ran.
		a.record(ResultManualUpdateRequired, false, "")
		return false
	}
	if ctx.Err() != nil {
		return false
	}
	capability := a.cfg.Capability()
	if capability.State != SelfUpdateAvailable {
		if capability.State == "homebrew_managed" || capability.State == "desktop_managed" {
			a.record(ResultManualUpdateRequired, false, "")
			return false
		}
		if a.lastApplyRefusal == nil || *a.lastApplyRefusal != capability {
			a.cfg.Log("auto-update: %s (download skipped)", capability.Message())
		}
		a.lastApplyRefusal = &capability
		_ = RecordApplyNotPermitted(a.cfg.Now(), capability, false, "")
		a.refresh()
		return false
	}
	a.lastApplyRefusal = nil

	release, err := a.cfg.Checker.CheckForUpdate()
	if err != nil {
		a.cfg.Log("auto-update: check failed: %v", err)
		a.record(ResultCheckFailed, true, "")
		return false
	}
	if release == nil {
		a.cfg.Log("auto-update: up to date")
		a.record(ResultUpToDate, true, "")
		return false
	}
	if ctx.Err() != nil {
		return false
	}

	// Homebrew-managed nodes (macOS) update through `brew upgrade`, not an
	// in-place swap that would corrupt the Cellar receipt (citadel-cli#1043).
	// Skip BEFORE downloading so a brew node doesn't fetch an asset it will
	// never apply. ApplyUpdate enforces the same rule as a backstop.
	if a.cfg.HomebrewManaged != nil && a.cfg.HomebrewManaged() {
		a.cfg.Log("auto-update: %s available but citadel is Homebrew-managed; update with `%s` (skipping in-place swap)", release.TagName, HomebrewUpdateCommand)
		a.record(ResultManualUpdateRequired, true, release.TagName)
		return false
	}

	if a.deferForBusy(release.TagName) {
		return false
	}

	a.cfg.Log("auto-update: new version available: %s, downloading...", release.TagName)
	attempt, err := a.cfg.NewAttempt()
	if err != nil {
		a.cfg.Log("auto-update: private attempt failed: %v", err)
		a.record(ResultDownloadFailed, true, release.TagName)
		return false
	}
	defer attempt.Cleanup()

	// Download + verify while jobs may still be running — this is the slow part
	// and does not require an idle node.
	if err := a.cfg.Checker.DownloadAndVerify(release, attempt.Candidate); err != nil {
		a.cfg.Log("auto-update: download/verify failed: %v", err)
		a.record(DownloadFailureResult(err), true, release.TagName)
		return false
	}
	if ctx.Err() != nil {
		return false
	}
	a.cfg.Log("auto-update: downloaded and verified %s", release.TagName)

	// Stop fetching new jobs, then wait for in-flight jobs to finish. Draining
	// BEFORE observing idle closes the race where a new job is picked up
	// between the idle check and the binary swap.
	if a.cfg.BeginDrain != nil {
		releaseDrain := a.cfg.BeginDrain()
		if releaseDrain != nil {
			defer func() {
				if !restarted {
					releaseDrain()
				}
			}()
		}
	}

	if err := a.waitForIdle(ctx); err != nil {
		a.cfg.Log("auto-update: %v; deferring to next cycle", err)
		a.record(ResultDrainDeferred, true, release.TagName)
		return false
	}
	if ctx.Err() != nil {
		a.cfg.Log("auto-update: context cancelled before apply")
		return false
	}
	// A session may have gained a human while jobs drained. Re-check right
	// before the swap; the drain is released by the deferred func above.
	if a.deferForBusy(release.TagName) {
		return false
	}

	// Apply the swap (atomic; validates the new binary and rolls back on
	// failure internally).
	applyResult, err := a.cfg.ApplyRelease(ctx, attempt.Candidate, "", release.TagName, Latest)
	if err != nil {
		a.cfg.Log("auto-update: apply failed: %v", err)
		a.record(ResultApplyFailed, true, release.TagName)
		return false
	}
	if applyResult.Disposition != Applied {
		a.cfg.Log("auto-update: installed release is already current or newer")
		a.record(ResultUpToDate, true, release.TagName)
		return false
	}
	if err := attempt.Cleanup(); err != nil {
		a.cfg.Log("auto-update: private attempt cleanup failed after apply: %v", err)
	}
	a.cfg.Log("auto-update: applied %s, restarting...", release.TagName)

	// Record the staged update for the new process / status cmd, and mark
	// restart_pending: the swap is on disk but the new process is not yet proven
	// running (citadel-cli#1134). This replaces the prior inline LoadState/
	// RecordUpdate/SaveState with the atomic, preference-preserving write.
	_ = RecordStagedUpdate(a.cfg.Now(), release.TagName)
	a.refresh()
	if ctx.Err() != nil {
		a.cfg.Log("auto-update: context cancelled after apply (new binary will load on next start)")
		return false
	}

	if err := a.cfg.Restart(); err != nil {
		// If restart fails the new binary is already in place; the supervisor
		// (systemd Restart=always / Windows SCM) will pick it up on the next
		// natural restart. Log and keep running on the old image for now.
		a.cfg.Log("auto-update: restart failed: %v (new binary will load on next restart)", err)
		a.record(ResultRestartFailed, true, release.TagName)
		return false
	}
	return true
}

// record persists one attempt outcome (best-effort) and refreshes the
// heartbeat snapshot. Telemetry failure never interrupts the updater.
func (a *AutoUpdater) record(result string, checked bool, latest string) {
	_ = RecordCheckResult(a.cfg.Now(), result, checked, latest)
	a.refresh()
}

// refresh triggers the configured heartbeat-snapshot rebuild, if any. It is
// called from the tick loop and Run start (outside runOnce's own recover), so
// it guards itself: a panic in the cmd-supplied snapshot builder must never
// take down the updater goroutine or the worker ("telemetry failure never
// interrupts a worker", citadel-cli#1134).
func (a *AutoUpdater) refresh() {
	if a.cfg.Refresh == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			a.cfg.Log("auto-update: snapshot refresh panic recovered: %v", r)
		}
	}()
	a.cfg.Refresh()
}

// waitForIdle blocks until ActiveJobs reports 0, ctx is cancelled, or the idle
// timeout elapses.
func (a *AutoUpdater) waitForIdle(ctx context.Context) error {
	if a.cfg.ActiveJobs == nil {
		return nil
	}
	deadline := a.cfg.Now().Add(a.cfg.IdleTimeout)
	ticks := a.cfg.IdleTicks
	if ticks == nil {
		ticker := time.NewTicker(a.cfg.IdlePollInterval)
		defer ticker.Stop()
		ticks = ticker.C
	}

	for {
		if ctx.Err() != nil {
			return fmt.Errorf("context cancelled while draining in-flight jobs")
		}
		if a.cfg.ActiveJobs() == 0 {
			return nil
		}
		if !a.cfg.Now().Before(deadline) {
			return fmt.Errorf("timed out after %s waiting for %d in-flight job(s) to finish",
				a.cfg.IdleTimeout, a.cfg.ActiveJobs())
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("context cancelled while draining in-flight jobs")
		case <-ticks:
		}
	}
}

// ParseInterval parses a human duration string (e.g. "1h", "30m") into a
// duration suitable for AutoUpdaterConfig.Interval. Empty input yields the
// default interval. Invalid input returns an error so misconfiguration is
// surfaced rather than silently ignored.
func ParseInterval(s string) (time.Duration, error) {
	if s == "" {
		return DefaultAutoUpdateInterval, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid auto-update interval %q: %w", s, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("auto-update interval must be positive, got %q", s)
	}
	return d, nil
}
