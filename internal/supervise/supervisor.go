package supervise

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// RestartPolicy decides when a module is restarted.
type RestartPolicy string

const (
	// RestartOnFailure restarts on a non-zero exit, an OOM kill, or
	// FailureThreshold consecutive failed probes.
	RestartOnFailure RestartPolicy = "on_failure"
	// RestartAlways restarts on any exit or any failed probe.
	RestartAlways RestartPolicy = "always"
	// RestartNever marks the module unresponsive instead of restarting it.
	RestartNever RestartPolicy = "never"
)

const (
	// BackoffBase is the delay before the first restart of a burst; each
	// further restart doubles it.
	BackoffBase = 5 * time.Second
	// BackoffCap bounds the delay between restarts.
	BackoffCap = 300 * time.Second
	// HealthyResetAfter is the healthy uptime that ends a restart burst. The
	// lifetime RestartCount is kept.
	HealthyResetAfter = 10 * time.Minute
	// PushInterval is the minimum gap between two pushes for one module.
	PushInterval = 5 * time.Second
	// DefaultMaxRetries applies when a config names none.
	DefaultMaxRetries = 3
)

// Backoff returns the delay before the n-th restart of a burst (n from 1):
// 5s, 10s, 20s and so on, capped at BackoffCap.
func Backoff(n int) time.Duration {
	if n < 1 {
		n = 1
	}
	d := BackoffBase
	for i := 1; i < n; i++ {
		d *= 2
		if d >= BackoffCap {
			return BackoffCap
		}
	}
	return d
}

// Health is a supervised module's observed state.
type Health string

const (
	// HealthStarting means nothing has been observed yet.
	HealthStarting Health = "starting"
	// HealthHealthy means running and, if a check is declared, passing it.
	HealthHealthy Health = "healthy"
	// HealthUnhealthy means a failure was seen and a restart is pending.
	HealthUnhealthy Health = "unhealthy"
	// HealthExited means the module exited and the policy does not restart it.
	HealthExited Health = "exited"
	// HealthUnresponsive means the retry budget is spent, or the policy is
	// never; supervision no longer restarts it.
	HealthUnresponsive Health = "unresponsive"
)

// Exit is what a Target reports about the module's process or container.
type Exit struct {
	// Running is true while the module is up; the other fields describe the
	// last stop and are read only when Running is false.
	Running   bool
	ExitCode  int
	OOMKilled bool
	// SystemdResult is the unit's Result= for a native module ("oom-kill",
	// "exit-code", ...); empty for a container.
	SystemdResult string
}

func (e Exit) failed() bool {
	return e.ExitCode != 0 || e.OOMKilled || (e.SystemdResult != "" && e.SystemdResult != "success")
}

// Target is the supervised module. For a container target the caller must
// create the container with the engine's restart policy set to "no", so the
// engine cannot restart it behind the retry budget.
type Target interface {
	// Inspect reports whether the module is running and, if not, how it
	// stopped.
	Inspect(ctx context.Context) (Exit, error)
	// Restart starts the module again.
	Restart(ctx context.Context) error
}

// Notifier is told about a status that must reach the control plane now.
// An error (for example while disconnected) is logged by the caller's
// notifier; supervision carries on and Status stays accurate.
type Notifier func(Status)

// Config is one module's supervision declaration.
type Config struct {
	Name   string
	Policy RestartPolicy
	// MaxRetries is the restart budget of one burst; zero means
	// DefaultMaxRetries.
	MaxRetries int
	// Check is the optional health check.
	Check *HealthCheck
}

// Validate refuses an unknown policy or a bad check.
func (c Config) Validate() error {
	if c.Name == "" {
		return errors.New("supervise: module name required")
	}
	switch c.Policy {
	case RestartOnFailure, RestartAlways, RestartNever:
	default:
		return fmt.Errorf("supervise: unknown restart policy %q", c.Policy)
	}
	if c.MaxRetries < 0 {
		return errors.New("supervise: negative max_retries")
	}
	if c.Check != nil {
		return c.Check.Validate()
	}
	return nil
}

func (c Config) maxRetries() int {
	if c.MaxRetries == 0 {
		return DefaultMaxRetries
	}
	return c.MaxRetries
}

// Status is the reportable supervision state of one module.
type Status struct {
	Name                string
	Health              Health
	RestartCount        int
	ConsecutiveFailures int
	// LastExitCode is nil until a stop has been observed.
	LastExitCode      *int
	OOMKilled         bool
	SystemdResult     string
	LastProbeReason   string
	LastHealthCheckAt time.Time
	UnresponsiveSince time.Time
}

// Supervisor supervises one module. Step is the whole decision; Run calls it
// on the check interval. It is safe for concurrent Status reads.
type Supervisor struct {
	cfg    Config
	target Target
	prober *Prober
	notify Notifier
	now    func() time.Time

	mu           sync.Mutex
	st           Status
	burst        int
	restartAt    time.Time // zero when no restart is pending
	healthySince time.Time
	lastPush     time.Time
	pushPending  bool
}

// New builds a supervisor. prober may be nil when cfg has no check; notify
// may be nil.
func New(cfg Config, target Target, prober *Prober, notify Notifier) (*Supervisor, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if target == nil {
		return nil, errors.New("supervise: target required")
	}
	if cfg.Check != nil && prober == nil {
		return nil, errors.New("supervise: health check needs a prober")
	}
	if notify == nil {
		notify = func(Status) {}
	}
	return &Supervisor{
		cfg: cfg, target: target, prober: prober, notify: notify, now: time.Now,
		st: Status{Name: cfg.Name, Health: HealthStarting},
	}, nil
}

// Status returns a copy of the current state.
func (s *Supervisor) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked()
}

func (s *Supervisor) snapshotLocked() Status {
	st := s.st
	if st.LastExitCode != nil {
		c := *st.LastExitCode
		st.LastExitCode = &c
	}
	return st
}

// Interval is how often Run calls Step.
func (s *Supervisor) Interval() time.Duration {
	if s.cfg.Check != nil {
		return s.cfg.Check.interval()
	}
	return DefaultProbeInterval
}

// Run calls Step every Interval until ctx ends.
func (s *Supervisor) Run(ctx context.Context) {
	t := time.NewTicker(s.Interval())
	defer t.Stop()
	for {
		s.Step(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Step observes the module once and acts on it: it records an exit, probes a
// running module, restarts when the policy and the backoff allow, and marks the
// module unresponsive when the budget is spent.
func (s *Supervisor) Step(ctx context.Context) {
	// Inspect and probe outside the lock; they may block up to the timeout.
	exit, inspectErr := s.target.Inspect(ctx)
	var probe *ProbeResult
	if inspectErr == nil && exit.Running && s.cfg.Check != nil {
		r := s.prober.Probe(ctx, *s.cfg.Check)
		probe = &r
	}

	s.mu.Lock()
	now := s.now()
	doRestart := s.decideLocked(now, exit, inspectErr, probe)
	s.mu.Unlock()

	if doRestart {
		err := s.target.Restart(ctx)
		s.mu.Lock()
		s.st.RestartCount++
		s.burst++
		s.restartAt = time.Time{}
		s.healthySince = time.Time{}
		s.st.ConsecutiveFailures = 0
		if err != nil {
			// A failed restart spends budget like a failed start would; the
			// next Step sees the module still down.
			s.st.Health = HealthUnhealthy
		} else {
			s.st.Health = HealthStarting
		}
		s.mu.Unlock()
	}
	s.flushPush()
}

// decideLocked updates state from one observation and reports whether a
// restart is due now.
func (s *Supervisor) decideLocked(now time.Time, exit Exit, inspectErr error, probe *ProbeResult) bool {
	if s.st.Health == HealthUnresponsive {
		// Terminal until a new deployment builds a new supervisor.
		return false
	}
	if inspectErr != nil {
		// Unknown is not a failure and not a pass: keep state, wait.
		return false
	}

	failed := false
	if !exit.Running {
		code := exit.ExitCode
		s.st.LastExitCode = &code
		s.st.OOMKilled = exit.OOMKilled
		s.st.SystemdResult = exit.SystemdResult
		s.healthySince = time.Time{}
		switch s.cfg.Policy {
		case RestartAlways, RestartNever:
			failed = true
		case RestartOnFailure:
			failed = exit.failed()
		}
		if !failed {
			s.st.Health = HealthExited
			s.restartAt = time.Time{}
			return false
		}
	} else if probe != nil {
		s.st.LastHealthCheckAt = now
		s.st.LastProbeReason = probe.Reason
		if probe.Healthy {
			s.st.ConsecutiveFailures = 0
		} else {
			s.st.ConsecutiveFailures++
			threshold := s.cfg.Check.threshold()
			if s.cfg.Policy == RestartAlways {
				threshold = 1
			}
			failed = s.st.ConsecutiveFailures >= threshold
		}
	}

	if !failed {
		if s.restartAt.IsZero() {
			s.st.Health = HealthHealthy
			if s.healthySince.IsZero() {
				s.healthySince = now
			}
			if s.burst > 0 && now.Sub(s.healthySince) >= HealthyResetAfter {
				s.burst = 0
			}
		}
		return false
	}

	if s.cfg.Policy == RestartNever || s.burst >= s.cfg.maxRetries() {
		s.markUnresponsiveLocked(now)
		return false
	}
	s.st.Health = HealthUnhealthy
	s.healthySince = time.Time{}
	if s.restartAt.IsZero() {
		s.restartAt = now.Add(Backoff(s.burst + 1))
	}
	return !now.Before(s.restartAt)
}

func (s *Supervisor) markUnresponsiveLocked(now time.Time) {
	s.st.Health = HealthUnresponsive
	s.st.UnresponsiveSince = now
	s.restartAt = time.Time{}
	// Unresponsive is terminal, so this runs once per supervisor: push it now
	// rather than at the next reconcile tick.
	s.pushPending = true
}

// flushPush sends a pending push unless one was sent within PushInterval; a
// held push goes out on a later Step.
func (s *Supervisor) flushPush() {
	s.mu.Lock()
	now := s.now()
	if !s.pushPending || (!s.lastPush.IsZero() && now.Sub(s.lastPush) < PushInterval) {
		s.mu.Unlock()
		return
	}
	s.pushPending = false
	s.lastPush = now
	st := s.snapshotLocked()
	s.mu.Unlock()
	s.notify(st)
}
