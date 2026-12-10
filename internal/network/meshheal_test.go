package network

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/ipn/ipnstate"
)

type fakeMeshBackend struct {
	mu sync.Mutex

	status    *ipnstate.Status
	statusErr error
	statusFn  func(context.Context) (*ipnstate.Status, error)

	redialErr error
	redialFn  func()

	reauthErr error
	redialed  int
	reauths   int
	keys      []string
}

func (f *fakeMeshBackend) BackendStatus(ctx context.Context) (*ipnstate.Status, error) {
	f.mu.Lock()
	fn, status, err := f.statusFn, f.status, f.statusErr
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return status, err
}

func (f *fakeMeshBackend) Redial(context.Context) error {
	f.mu.Lock()
	f.redialed++
	fn, err := f.redialFn, f.redialErr
	f.mu.Unlock()
	if fn != nil {
		fn()
	}
	return err
}

func (f *fakeMeshBackend) Reauth(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reauths++
	f.keys = append(f.keys, key)
	return f.reauthErr
}

func (f *fakeMeshBackend) setStatus(status *ipnstate.Status) {
	f.mu.Lock()
	f.status = status
	f.mu.Unlock()
}

func (f *fakeMeshBackend) counts() (redials, reauths int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.redialed, f.reauths
}

func runningOnlineStatus() *ipnstate.Status {
	return &ipnstate.Status{BackendState: "Running", Self: &ipnstate.PeerStatus{Online: true}}
}

// noJitter makes backoff assertions exact; jitter has its own test.
func noJitter(time.Duration) time.Duration { return 0 }

func runningOfflineStatus() *ipnstate.Status {
	return &ipnstate.Status{BackendState: "Running", Self: &ipnstate.PeerStatus{Online: false}}
}

func TestMeshControlStateFor(t *testing.T) {
	now := time.Date(2026, 10, 27, 21, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		marker *MeshSessionMarker
		want   MeshControlState
	}{
		{"missing marker", nil, MeshControlUnknown},
		{"old check", &MeshSessionMarker{LastCheckAt: now.Add(-3 * time.Minute), LastMapUpdateAt: now}, MeshControlUnknown},
		{"fresh and healthy", &MeshSessionMarker{LastCheckAt: now, LastMapUpdateAt: now}, MeshControlConnected},
		{"fresh but old map update", &MeshSessionMarker{LastCheckAt: now, LastMapUpdateAt: now.Add(-5 * time.Minute)}, MeshControlStale},
		{"fresh but unhealthy", &MeshSessionMarker{LastCheckAt: now, LastMapUpdateAt: now, UnhealthyFrom: now.Add(-2 * time.Minute)}, MeshControlStale},
		{"fresh but never updated map", &MeshSessionMarker{LastCheckAt: now}, MeshControlStale},
		{"future check time", &MeshSessionMarker{LastCheckAt: now.Add(time.Hour), LastMapUpdateAt: now}, MeshControlUnknown},
		{"future map update", &MeshSessionMarker{LastCheckAt: now, LastMapUpdateAt: now.Add(time.Minute)}, MeshControlStale},
		{"status unavailable", &MeshSessionMarker{LastCheckAt: now, LastMapUpdateAt: now, StatusUnavailable: true}, MeshControlUnknown},
		{"unhealthy status unavailable", &MeshSessionMarker{LastCheckAt: now, LastMapUpdateAt: now, UnhealthyFrom: now, StatusUnavailable: true}, MeshControlUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := MeshControlStateFor(tc.marker, now); got != tc.want {
				t.Fatalf("state = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMeshSessionMarkerThrottlesWritesAndAlwaysWritesStateChanges(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	markerPath := filepath.Join(dir, meshSessionMarkerFile)

	write := func(marker MeshSessionMarker) {
		t.Helper()
		if err := RecordMeshSessionObservation(dir, marker); err != nil {
			t.Fatalf("record marker: %v", err)
		}
	}
	readData := func() []byte {
		t.Helper()
		data, err := os.ReadFile(markerPath)
		if err != nil {
			t.Fatalf("read marker: %v", err)
		}
		return data
	}

	write(MeshSessionMarker{LastCheckAt: base, LastMapUpdateAt: base})
	first := readData()

	// A healthy sample inside the write interval must not rewrite the file.
	write(MeshSessionMarker{LastCheckAt: base.Add(30 * time.Second), LastMapUpdateAt: base.Add(30 * time.Second)})
	if string(readData()) != string(first) {
		t.Fatal("marker was rewritten inside the throttle interval")
	}

	// A state change is immediate, even inside the interval.
	write(MeshSessionMarker{LastCheckAt: base.Add(31 * time.Second), LastMapUpdateAt: base, UnhealthyFrom: base.Add(31 * time.Second)})
	loaded := LoadMeshSessionMarker(dir)
	if loaded == nil || loaded.UnhealthyFrom.IsZero() || loaded.LastCheckAt != base.Add(31*time.Second) {
		t.Fatalf("state change did not rewrite marker: %+v", loaded)
	}

	// At the interval boundary another healthy write is allowed.
	write(MeshSessionMarker{LastCheckAt: base.Add(60 * time.Second), LastMapUpdateAt: base.Add(60 * time.Second)})
	loaded = LoadMeshSessionMarker(dir)
	if loaded == nil || !loaded.UnhealthyFrom.IsZero() || loaded.LastCheckAt != base.Add(60*time.Second) {
		t.Fatalf("boundary write did not land: %+v", loaded)
	}
}

func TestMeshSessionMarkerJitterNeverReadsUnknown(t *testing.T) {
	base := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	// Includes later ticks with smaller positive/schedule-relative offsets than
	// the tick that last wrote, plus the no-jitter case.
	jitter := []time.Duration{0, time.Second, -time.Second, time.Second, -time.Second, 0}
	const ticks = 20

	for _, writeDelay := range []time.Duration{0, 5 * time.Second} {
		t.Run("writeDelay="+writeDelay.String(), func(t *testing.T) {
			dir := t.TempDir()
			var now time.Time
			backend := &fakeMeshBackend{status: runningOnlineStatus()}
			healer := NewMeshHealer(MeshHealerConfig{
				Dir:     dir,
				Backend: backend,
				Now:     func() time.Time { return now },
			})

			writeAt := func(i int) time.Time {
				tick := base.Add(time.Duration(i) * MeshHealCheckInterval)
				return tick.Add(jitter[i%len(jitter)]).Add(writeDelay)
			}

			// The reader clock advances in real time, one second per step.
			// At each step it first reads the marker as it exists on disk at
			// that instant, then runs any tick whose write time it has
			// reached. A read at a write instant therefore sees the previous
			// marker, which is the oldest a concurrent reader can observe.
			next := 0
			for reader := writeAt(0); reader.Before(writeAt(ticks)); reader = reader.Add(time.Second) {
				if next > 0 {
					marker := LoadMeshSessionMarker(dir)
					if state := MeshControlStateFor(marker, reader); state != MeshControlConnected {
						t.Fatalf("after tick %d: healthy session read %q at %s (marker %+v)", next-1, state, reader, marker)
					}
				}
				for next < ticks && !reader.Before(writeAt(next)) {
					now = writeAt(next)
					healer.Tick(context.Background())
					next++
				}
			}
			if next != ticks {
				t.Fatalf("ran %d ticks, want %d", next, ticks)
			}
		})
	}
}

func TestMeshHealerBackoffAndRecovery(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	backend := &fakeMeshBackend{status: runningOfflineStatus(), redialErr: errors.New("control unavailable")}
	healer := NewMeshHealer(MeshHealerConfig{
		Dir:     dir,
		Backend: backend,
		Jitter:  noJitter,
		Now:     func() time.Time { return now },
	})

	healer.Tick(context.Background()) // first unhealthy sample starts the window
	if redials, _ := backend.counts(); redials != 0 {
		t.Fatalf("redialed before stale window: %d", redials)
	}

	now = now.Add(meshHealStaleAfter - time.Second)
	healer.Tick(context.Background())
	if redials, _ := backend.counts(); redials != 0 {
		t.Fatalf("redialed inside stale window: %d", redials)
	}

	now = now.Add(time.Second)
	healer.Tick(context.Background())
	if redials, _ := backend.counts(); redials != 1 {
		t.Fatalf("redials after stale window = %d, want 1", redials)
	}
	if healer.retryInterval != meshHealRetryBase {
		t.Fatalf("retry interval = %s, want %s", healer.retryInterval, meshHealRetryBase)
	}

	now = now.Add(meshHealRetryBase - time.Second)
	healer.Tick(context.Background())
	if redials, _ := backend.counts(); redials != 1 {
		t.Fatalf("second redial inside interval: %d", redials)
	}

	now = now.Add(time.Second)
	healer.Tick(context.Background())
	if redials, _ := backend.counts(); redials != 2 {
		t.Fatalf("redials after interval = %d, want 2", redials)
	}
	if healer.retryInterval != 2*meshHealRetryBase {
		t.Fatalf("retry interval did not grow: %s", healer.retryInterval)
	}

	// Recovery resets the outage window and the backoff.
	backend.setStatus(runningOnlineStatus())
	now = now.Add(time.Second)
	healer.Tick(context.Background())
	if !healer.unhealthyFrom.IsZero() || healer.retryInterval != 0 || !healer.lastAttempt.IsZero() {
		t.Fatalf("healthy sample did not reset healer state: unhealthyFrom=%s interval=%s lastAttempt=%s",
			healer.unhealthyFrom, healer.retryInterval, healer.lastAttempt)
	}

	// A second outage must earn a full stale window again.
	backend.setStatus(runningOfflineStatus())
	now = now.Add(10 * time.Second)
	healer.Tick(context.Background())
	now = now.Add(meshHealStaleAfter - time.Second)
	healer.Tick(context.Background())
	if redials, _ := backend.counts(); redials != 2 {
		t.Fatalf("second outage redialed before stale window: %d", redials)
	}
	now = now.Add(time.Second)
	healer.Tick(context.Background())
	if redials, _ := backend.counts(); redials != 3 {
		t.Fatalf("second outage redials = %d, want 3", redials)
	}
}

func TestMeshHealerRetryIntervalPinsAtCap(t *testing.T) {
	now := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	backend := &fakeMeshBackend{status: runningOfflineStatus(), redialErr: errors.New("control unavailable")}
	healer := NewMeshHealer(MeshHealerConfig{
		Dir:     t.TempDir(),
		Backend: backend,
		Jitter:  noJitter,
		Now:     func() time.Time { return now },
	})

	healer.Tick(context.Background())
	now = now.Add(meshHealStaleAfter)
	for i := 0; i < 10 && healer.retryInterval != meshHealRetryMax; i++ {
		healer.Tick(context.Background())
		now = now.Add(healer.retryInterval)
	}
	if healer.retryInterval != meshHealRetryMax {
		t.Fatalf("retry interval = %s, want cap %s", healer.retryInterval, meshHealRetryMax)
	}

	before, _ := backend.counts()
	now = now.Add(meshHealRetryMax)
	healer.Tick(context.Background())
	after, _ := backend.counts()
	if after != before+1 {
		t.Fatalf("attempt at cap did not fire: before=%d after=%d", before, after)
	}
	if healer.retryInterval != meshHealRetryMax {
		t.Fatalf("retry interval moved past cap: %s", healer.retryInterval)
	}
}

func TestMeshHealerRecoveryGatedOnPlatformHealth(t *testing.T) {
	now := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	backend := &fakeMeshBackend{status: runningOfflineStatus(), redialErr: errors.New("control unavailable")}
	reauthCalls := 0
	healer := NewMeshHealer(MeshHealerConfig{
		Dir:             t.TempDir(),
		Backend:         backend,
		PlatformHealthy: func(context.Context) bool { return false },
		Reauth: func(context.Context) (string, error) {
			reauthCalls++
			return "hskey-fixture", nil
		},
		Now: func() time.Time { return now },
	})

	// Drive well past the stale window; a failing platform health check must
	// suppress both re-dial and re-auth entirely.
	for i := 0; i < 20; i++ {
		healer.Tick(context.Background())
		now = now.Add(MeshHealCheckInterval)
	}
	redials, reauths := backend.counts()
	if redials != 0 || reauths != 0 || reauthCalls != 0 {
		t.Fatalf("unhealthy platform still recovered: redials=%d reauths=%d reauthFetches=%d", redials, reauths, reauthCalls)
	}
}

func TestMeshHealerDoesNotReauthStillRunningSession(t *testing.T) {
	now := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	backend := &fakeMeshBackend{status: runningOfflineStatus(), redialErr: errors.New("control unavailable")}
	reauthCalls := 0
	healer := NewMeshHealer(MeshHealerConfig{
		Dir:     t.TempDir(),
		Backend: backend,
		Reauth: func(context.Context) (string, error) {
			reauthCalls++
			return "hskey-fixture", nil
		},
		Now: func() time.Time { return now },
	})

	healer.Tick(context.Background())
	now = now.Add(meshHealStaleAfter)
	healer.Tick(context.Background())

	redials, reauths := backend.counts()
	if redials != 1 {
		t.Fatalf("redials = %d, want 1", redials)
	}
	if reauths != 0 || reauthCalls != 0 {
		t.Fatalf("still-Running session consumed an authkey: reauths=%d reauthFetches=%d", reauths, reauthCalls)
	}
}

func TestMeshHealerFallsBackToAuthkeyWhenNeedsLogin(t *testing.T) {
	now := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	backend := &fakeMeshBackend{status: runningOfflineStatus(), redialErr: errors.New("control unavailable")}
	backend.redialFn = func() {
		backend.setStatus(&ipnstate.Status{BackendState: "NeedsLogin"})
	}
	healer := NewMeshHealer(MeshHealerConfig{
		Dir:     t.TempDir(),
		Backend: backend,
		Reauth:  func(context.Context) (string, error) { return "hskey-fixture", nil },
		Now:     func() time.Time { return now },
	})

	healer.Tick(context.Background())
	now = now.Add(meshHealStaleAfter)
	healer.Tick(context.Background())

	redials, reauths := backend.counts()
	if redials != 1 || reauths != 1 {
		t.Fatalf("redials=%d reauths=%d, want 1/1", redials, reauths)
	}
	if len(backend.keys) != 1 || backend.keys[0] != "hskey-fixture" {
		t.Fatalf("reauth keys = %v", backend.keys)
	}
}

func TestMeshHealerDoesNotReauthOnStatusErrorText(t *testing.T) {
	now := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	backend := &fakeMeshBackend{
		statusErr: errors.New("needs login; key expired; not authorized"),
		redialErr: errors.New("control unavailable"),
	}
	reauthCalls := 0
	healer := NewMeshHealer(MeshHealerConfig{
		Dir:             t.TempDir(),
		Backend:         backend,
		PlatformHealthy: func(context.Context) bool { return true },
		Reauth: func(context.Context) (string, error) {
			reauthCalls++
			return "hskey-fixture", nil
		},
		Now: func() time.Time { return now },
	})

	// Status is never available, only error text. Error text alone must
	// never mint or apply an authkey, and a status call that keeps failing is
	// not proof the session is stuck, so it must not trigger a re-dial either.
	for i := 0; i < 20; i++ {
		healer.Tick(context.Background())
		now = now.Add(MeshHealCheckInterval)
	}
	redials, reauths := backend.counts()
	if redials != 0 {
		t.Fatalf("redials = %d, want 0 without proof of a stuck session", redials)
	}
	if reauthCalls != 0 || reauths != 0 {
		t.Fatalf("status error text triggered reauth: reauthFetches=%d reauths=%d", reauthCalls, reauths)
	}
}

func TestMeshHealerFallsBackToAuthkeyWhenKeyExpired(t *testing.T) {
	start := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	redialAt := start.Add(meshHealStaleAfter)
	keyExpiry := redialAt.Add(-time.Minute)
	cases := []struct {
		name string
		self *ipnstate.PeerStatus
	}{
		{"self expired", &ipnstate.PeerStatus{Online: false, Expired: true}},
		{"key expiry passed", &ipnstate.PeerStatus{Online: false, Expired: false, KeyExpiry: &keyExpiry}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := start
			backend := &fakeMeshBackend{status: runningOfflineStatus(), redialErr: errors.New("control unavailable")}
			backend.redialFn = func() {
				backend.setStatus(&ipnstate.Status{BackendState: "Running", Self: tc.self})
			}
			reauthCalls := 0
			healer := NewMeshHealer(MeshHealerConfig{
				Dir:     t.TempDir(),
				Backend: backend,
				Reauth: func(context.Context) (string, error) {
					reauthCalls++
					return "hskey-fixture", nil
				},
				Now: func() time.Time { return now },
			})

			healer.Tick(context.Background())
			now = redialAt
			healer.Tick(context.Background())

			redials, reauths := backend.counts()
			if redials != 1 || reauthCalls != 1 || reauths != 1 {
				t.Fatalf("redials=%d reauthFetches=%d reauths=%d, want 1/1/1", redials, reauthCalls, reauths)
			}
			if len(backend.keys) != 1 || backend.keys[0] != "hskey-fixture" {
				t.Fatalf("reauth keys = %v", backend.keys)
			}
		})
	}
}

func expiredKeyStatus() *ipnstate.Status {
	return &ipnstate.Status{BackendState: "Running", Self: &ipnstate.PeerStatus{Online: false, Expired: true}}
}

func TestMeshHealerMintsAtMostOneAuthkeyPerUnhealthyStreak(t *testing.T) {
	now := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	backend := &fakeMeshBackend{status: expiredKeyStatus(), redialErr: errors.New("control unavailable")}
	reauthCalls := 0
	healer := NewMeshHealer(MeshHealerConfig{
		Dir:             t.TempDir(),
		Backend:         backend,
		PlatformHealthy: func(context.Context) bool { return true },
		Reauth: func(context.Context) (string, error) {
			reauthCalls++
			return "hskey-fixture", nil
		},
		Now: func() time.Time { return now },
	})

	// Two hours of 30 s ticks: Redial fails fast on every backoff attempt and
	// the key stays expired, so every attempt would qualify for a fallback.
	for i := 0; i < 240; i++ {
		healer.Tick(context.Background())
		now = now.Add(MeshHealCheckInterval)
	}
	redials, reauths := backend.counts()
	if redials < 5 {
		t.Fatalf("redials = %d, want repeated attempts across the streak", redials)
	}
	if reauthCalls != 1 || reauths != 1 {
		t.Fatalf("one unhealthy streak: reauthFetches=%d reauths=%d, want 1/1", reauthCalls, reauths)
	}

	// A healthy sample ends the streak; a new outage may fetch one more key.
	backend.setStatus(runningOnlineStatus())
	healer.Tick(context.Background())
	backend.setStatus(expiredKeyStatus())
	for i := 0; i < 240; i++ {
		now = now.Add(MeshHealCheckInterval)
		healer.Tick(context.Background())
	}
	if _, reauths = backend.counts(); reauthCalls != 2 || reauths != 2 {
		t.Fatalf("two unhealthy streaks: reauthFetches=%d reauths=%d, want 2/2", reauthCalls, reauths)
	}
}

func TestMeshHealerDoesNotMintWhenRedialAccessDenied(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"localapi access denied", fmt.Errorf("start: %w", &local.AccessDeniedError{})},
		{"socket permission denied", fmt.Errorf("dial local socket: %w", syscall.EACCES)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
			backend := &fakeMeshBackend{status: expiredKeyStatus(), redialErr: tc.err}
			reauthCalls := 0
			healer := NewMeshHealer(MeshHealerConfig{
				Dir:             t.TempDir(),
				Backend:         backend,
				PlatformHealthy: func(context.Context) bool { return true },
				Reauth: func(context.Context) (string, error) {
					reauthCalls++
					return "hskey-fixture", nil
				},
				Now: func() time.Time { return now },
			})

			for i := 0; i < 40; i++ {
				healer.Tick(context.Background())
				now = now.Add(MeshHealCheckInterval)
			}
			redials, reauths := backend.counts()
			if redials < 1 {
				t.Fatalf("redials = %d, want >= 1", redials)
			}
			if reauthCalls != 0 || reauths != 0 {
				t.Fatalf("access-denied redial fetched an authkey: reauthFetches=%d reauths=%d", reauthCalls, reauths)
			}
		})
	}
}

func TestMeshHealerReauthsWhenSuccessfulRedialLeavesNeedsLogin(t *testing.T) {
	now := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	backend := &fakeMeshBackend{status: runningOfflineStatus()}
	// A successful Redial can still park the backend in NeedsLogin (Start does
	// not error on that), so the status after it is what decides the fallback.
	backend.redialFn = func() {
		backend.setStatus(&ipnstate.Status{BackendState: "NeedsLogin"})
	}
	reauthCalls := 0
	healer := NewMeshHealer(MeshHealerConfig{
		Dir:             t.TempDir(),
		Backend:         backend,
		PlatformHealthy: func(context.Context) bool { return true },
		Reauth: func(context.Context) (string, error) {
			reauthCalls++
			return "hskey-fixture", nil
		},
		Jitter: noJitter,
		Now:    func() time.Time { return now },
	})

	healer.Tick(context.Background())
	now = now.Add(meshHealStaleAfter)
	healer.Tick(context.Background())

	redials, reauths := backend.counts()
	if redials != 1 || reauthCalls != 1 || reauths != 1 {
		t.Fatalf("redials=%d reauthFetches=%d reauths=%d, want 1/1/1", redials, reauthCalls, reauths)
	}
	if len(backend.keys) != 1 || backend.keys[0] != "hskey-fixture" {
		t.Fatalf("reauth keys = %v", backend.keys)
	}
}

func TestMeshHealerSuccessfulRedialOnRunningSessionNeverMints(t *testing.T) {
	now := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	backend := &fakeMeshBackend{status: runningOfflineStatus()}
	reauthCalls := 0
	healer := NewMeshHealer(MeshHealerConfig{
		Dir:             t.TempDir(),
		Backend:         backend,
		PlatformHealthy: func(context.Context) bool { return true },
		Reauth: func(context.Context) (string, error) {
			reauthCalls++
			return "hskey-fixture", nil
		},
		Jitter: noJitter,
		Now:    func() time.Time { return now },
	})

	for i := 0; i < 40; i++ {
		healer.Tick(context.Background())
		now = now.Add(MeshHealCheckInterval)
	}
	redials, reauths := backend.counts()
	if redials < 1 {
		t.Fatalf("redials = %d, want >= 1", redials)
	}
	if reauthCalls != 0 || reauths != 0 {
		t.Fatalf("still-Running session fetched an authkey: reauthFetches=%d reauths=%d", reauthCalls, reauths)
	}
}

func TestMeshHealerDoesNotRedialWhileAppliedAuthkeyLoginMayBeInFlight(t *testing.T) {
	now := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	backend := &fakeMeshBackend{status: runningOfflineStatus()}
	backend.redialFn = func() {
		backend.setStatus(&ipnstate.Status{BackendState: "NeedsLogin"})
	}
	healer := NewMeshHealer(MeshHealerConfig{
		Dir:             t.TempDir(),
		Backend:         backend,
		PlatformHealthy: func(context.Context) bool { return true },
		Reauth:          func(context.Context) (string, error) { return "hskey-fixture", nil },
		Jitter:          noJitter,
		Now:             func() time.Time { return now },
	})

	healer.Tick(context.Background())
	now = now.Add(meshHealStaleAfter)
	healer.Tick(context.Background()) // Redial, then Reauth applies the key
	redials, reauths := backend.counts()
	if redials != 1 || reauths != 1 {
		t.Fatalf("redials=%d reauths=%d, want 1/1", redials, reauths)
	}

	// The next tick is still NeedsLogin and is past the retry backoff, but the
	// authkey login may not have finished. A Redial here would discard it and
	// the one-key guard would then prevent a retry, so the reauth grace alone
	// must hold it off.
	now = now.Add(meshHealRetryBase + time.Second)
	healer.Tick(context.Background())
	if redials, _ := backend.counts(); redials != 1 {
		t.Fatalf("redialed during authkey login grace: %d", redials)
	}

	now = now.Add(meshHealReauthGrace)
	healer.Tick(context.Background())
	if redials, _ := backend.counts(); redials != 2 {
		t.Fatalf("redials after login grace = %d, want 2", redials)
	}
	if _, reauths := backend.counts(); reauths != 1 {
		t.Fatalf("second authkey minted in one streak: %d", reauths)
	}
}

func TestMeshHealerRetryWaitUsesBoundedJitter(t *testing.T) {
	base := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)

	draws := []struct {
		name string
		draw func(max time.Duration) time.Duration
	}{
		// Valid draws are in [0, max): none and half the spread.
		{"no draw", func(time.Duration) time.Duration { return 0 }},
		{"half draw", func(max time.Duration) time.Duration { return max / 2 }},
	}
	cases := []struct {
		name         string
		attempts     int
		wantInterval time.Duration
		wantSpread   time.Duration
	}{
		// attempts is how many recovery attempts it takes to reach the
		// interval: the backoff doubles from 1m and stops at the 15m cap.
		{"1m", 1, meshHealRetryBase, 2 * MeshHealCheckInterval},
		{"2m", 2, 2 * meshHealRetryBase, 2 * MeshHealCheckInterval},
		{"15m", 5, meshHealRetryMax, meshHealRetryMax / 2},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var firingTicks []time.Duration
			for _, d := range draws {
				now := base
				// Earlier attempts use no draw so the interval sequence is exact;
				// the final attempt uses the draw under test.
				draw := func(time.Duration) time.Duration { return 0 }
				var gotSpread time.Duration
				backend := &fakeMeshBackend{status: runningOfflineStatus(), redialErr: errors.New("control unavailable")}
				healer := NewMeshHealer(MeshHealerConfig{
					Dir:     t.TempDir(),
					Backend: backend,
					Jitter: func(max time.Duration) time.Duration {
						gotSpread = max
						return draw(max)
					},
					Now: func() time.Time { return now },
				})
				ctx := context.Background()

				healer.Tick(ctx) // start the unhealthy streak
				now = now.Add(meshHealStaleAfter)

				for attempt := 1; attempt <= tc.attempts; attempt++ {
					if attempt == tc.attempts {
						draw = d.draw
					}
					healer.Tick(ctx)
					if redials, _ := backend.counts(); redials != attempt {
						t.Fatalf("%s: redials = %d at attempt %d, want %d", d.name, redials, attempt, attempt)
					}
					if attempt < tc.attempts {
						now = now.Add(healer.retryWait)
					}
				}

				if gotSpread != tc.wantSpread {
					t.Fatalf("%s: jitter spread = %s, want %s", d.name, gotSpread, tc.wantSpread)
				}
				if healer.retryInterval != tc.wantInterval {
					t.Fatalf("%s: retry interval = %s, want %s", d.name, healer.retryInterval, tc.wantInterval)
				}
				wantWait := max(tc.wantInterval-d.draw(tc.wantSpread), MeshHealCheckInterval)
				if healer.retryWait != wantWait {
					t.Fatalf("%s: retry wait = %s, want %s", d.name, healer.retryWait, wantWait)
				}

				// Walk a 30s tick progression from the attempt time. The first
				// tick at or after retryWait must be the one that re-dials: no
				// earlier tick may fire, and a wait on a tick boundary must fire
				// exactly at retryWait rather than a nanosecond before it.
				attemptAt := now
				before, _ := backend.counts()
				var fired time.Duration
				for tick := time.Duration(1); tick <= 40; tick++ {
					now = attemptAt.Add(tick * MeshHealCheckInterval)
					healer.Tick(ctx)
					if redials, _ := backend.counts(); redials > before {
						fired = tick * MeshHealCheckInterval
						break
					}
				}
				if fired == 0 {
					t.Fatalf("%s: no redial within the tick horizon", d.name)
				}
				if fired < wantWait {
					t.Fatalf("%s: redialed at %s, before retryWait %s", d.name, fired, wantWait)
				}
				if fired-MeshHealCheckInterval >= wantWait {
					t.Fatalf("%s: skipped the first tick after retryWait: fired at %s, want %s", d.name, fired, wantWait)
				}
				if wantWait%MeshHealCheckInterval == 0 && fired != wantWait {
					t.Fatalf("%s: fired at %s, want retryWait %s", d.name, fired, wantWait)
				}
				firingTicks = append(firingTicks, fired)
			}

			// The two draws must land on different ticks, or nodes that lost the
			// same control plane still redial in lockstep.
			if len(firingTicks) == 2 && firingTicks[0] == firingTicks[1] {
				t.Fatalf("both jitter draws fire on tick %s", firingTicks[0])
			}
		})
	}

	// The default jitter is in [0, max), so a wait stays within the interval
	// and never drops below one check interval.
	for _, spread := range []time.Duration{2 * MeshHealCheckInterval, meshHealRetryMax / 2} {
		for i := 0; i < 100; i++ {
			got := defaultMeshHealJitter(spread)
			if got < 0 || got >= spread {
				t.Fatalf("default jitter = %s, want [0, %s)", got, spread)
			}
		}
	}
}

func TestMeshHealerStatusUnavailableDoesNotStartStaleWindow(t *testing.T) {
	now := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	backend := &fakeMeshBackend{statusErr: errors.New("local api unavailable")}
	healer := NewMeshHealer(MeshHealerConfig{
		Dir:     t.TempDir(),
		Backend: backend,
		Jitter:  noJitter,
		Now:     func() time.Time { return now },
	})

	for i := 0; i < 10; i++ {
		healer.Tick(context.Background())
		now = now.Add(MeshHealCheckInterval)
	}
	if redials, _ := backend.counts(); redials != 0 {
		t.Fatalf("redialed without a status observation: %d", redials)
	}
	if !healer.unhealthyFrom.IsZero() {
		t.Fatalf("status errors started an unhealthy window at %s", healer.unhealthyFrom)
	}
	marker := LoadMeshSessionMarker(healer.cfg.Dir)
	if marker == nil || !marker.StatusUnavailable {
		t.Fatalf("marker did not record unavailable status: %+v", marker)
	}
	if got := MeshControlStateFor(marker, now); got != MeshControlUnknown {
		t.Fatalf("unavailable marker state = %q, want unknown", got)
	}

	// The first real unhealthy sample starts the window now, not before the
	// status call failed.
	backend.mu.Lock()
	backend.status = runningOfflineStatus()
	backend.statusErr = nil
	backend.mu.Unlock()
	healer.Tick(context.Background())
	if healer.unhealthyFrom != now {
		t.Fatalf("unhealthy window starts %s, want %s", healer.unhealthyFrom, now)
	}
	now = now.Add(meshHealStaleAfter)
	healer.Tick(context.Background())
	if redials, _ := backend.counts(); redials != 1 {
		t.Fatalf("redials after observed stale window = %d, want 1", redials)
	}
}

func TestMeshSessionMarkerBackwardClockStepDropsFutureTimestamps(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	if err := RecordMeshSessionObservation(dir, MeshSessionMarker{LastCheckAt: base, LastMapUpdateAt: base}); err != nil {
		t.Fatal(err)
	}

	steppedBack := base.Add(-time.Hour)
	if err := RecordMeshSessionObservation(dir, MeshSessionMarker{LastCheckAt: steppedBack, LastMapUpdateAt: steppedBack}); err != nil {
		t.Fatal(err)
	}
	marker := LoadMeshSessionMarker(dir)
	if marker == nil {
		t.Fatal("marker disappeared after clock step")
	}
	if marker.LastCheckAt != steppedBack || marker.LastMapUpdateAt != steppedBack {
		t.Fatalf("marker kept future timestamps: %+v", marker)
	}
}

type busyTryMeshBackend struct {
	*fakeMeshBackend
}

func (b *busyTryMeshBackend) TryRedial(context.Context) (bool, error) { return false, errMeshStartBusy }

func (b *busyTryMeshBackend) TryReauth(ctx context.Context, key string) (bool, error) {
	return true, b.Reauth(ctx, key)
}

// A TryRedial that finds another Start in flight did not attempt anything. It
// must not mint the streak's one authkey or advance the retry backoff.
func TestMeshHealerBusyRedialDoesNotConsumeAuthkey(t *testing.T) {
	now := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	backend := &busyTryMeshBackend{fakeMeshBackend: &fakeMeshBackend{status: &ipnstate.Status{BackendState: "NeedsLogin"}}}
	reauthCalls := 0
	healer := NewMeshHealer(MeshHealerConfig{
		Dir:             t.TempDir(),
		Backend:         backend,
		PlatformHealthy: func(context.Context) bool { return true },
		Reauth: func(context.Context) (string, error) {
			reauthCalls++
			return "hskey-fixture", nil
		},
		Jitter: noJitter,
		Now:    func() time.Time { return now },
	})

	healer.Tick(context.Background())
	now = now.Add(meshHealStaleAfter)
	healer.Tick(context.Background())

	redials, reauths := backend.counts()
	if redials != 0 || reauthCalls != 0 || reauths != 0 {
		t.Fatalf("busy redial: redials=%d reauthFetches=%d reauths=%d, want 0/0/0", redials, reauthCalls, reauths)
	}
	if healer.retryInterval != 0 || healer.retryWait != 0 {
		t.Fatalf("busy redial advanced backoff: interval=%s wait=%s", healer.retryInterval, healer.retryWait)
	}
}

// A busy TryRedial after a real attempt made no attempt at all: it must not
// move lastAttempt (which would restart the backoff) or count a redial.
type busyAfterMeshBackend struct {
	*fakeMeshBackend
	busy bool
}

func (b *busyAfterMeshBackend) TryRedial(ctx context.Context) (bool, error) {
	if b.busy {
		return false, errMeshStartBusy
	}
	return true, b.Redial(ctx)
}

func (b *busyAfterMeshBackend) TryReauth(ctx context.Context, key string) (bool, error) {
	return true, b.Reauth(ctx, key)
}

func TestMeshHealerBusyRedialAfterRetryKeepsLastAttempt(t *testing.T) {
	now := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	backend := &busyAfterMeshBackend{fakeMeshBackend: &fakeMeshBackend{status: runningOfflineStatus()}}
	healer := NewMeshHealer(MeshHealerConfig{
		Dir:             t.TempDir(),
		Backend:         backend,
		PlatformHealthy: func(context.Context) bool { return true },
		Jitter:          noJitter,
		Now:             func() time.Time { return now },
	})

	healer.Tick(context.Background())
	now = now.Add(meshHealStaleAfter)
	healer.Tick(context.Background()) // real attempt #1
	firstAttempt := healer.lastAttempt
	if firstAttempt.IsZero() {
		t.Fatal("first attempt did not set lastAttempt")
	}

	backend.busy = true
	now = now.Add(healer.retryWait)
	healer.Tick(context.Background())
	if healer.lastAttempt != firstAttempt {
		t.Fatalf("busy redial moved lastAttempt from %s to %s", firstAttempt, healer.lastAttempt)
	}
	if redials, _ := backend.counts(); redials != 1 {
		t.Fatalf("busy redial counted an attempt: %d", redials)
	}
}

// A busy TryReauth applied no key, so it must not spend the streak's one
// authkey budget: a later attempt still gets to mint and apply one.
type busyReauthMeshBackend struct {
	*fakeMeshBackend
	busyErr error
}

func (b *busyReauthMeshBackend) TryRedial(ctx context.Context) (bool, error) {
	return true, b.Redial(ctx)
}

// TryReauth reports a launched Start for every error except busy, matching
// tryStart: a context error here means Start(AuthKey) outlived the deadline.
func (b *busyReauthMeshBackend) TryReauth(ctx context.Context, key string) (bool, error) {
	if b.busyErr != nil {
		return !errors.Is(b.busyErr, errMeshStartBusy), b.busyErr
	}
	return true, b.Reauth(ctx, key)
}

func TestMeshHealerBusyReauthDoesNotBurnStreak(t *testing.T) {
	now := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	backend := &busyReauthMeshBackend{
		fakeMeshBackend: &fakeMeshBackend{status: &ipnstate.Status{BackendState: "NeedsLogin"}},
		busyErr:         errMeshStartBusy,
	}
	reauthCalls := 0
	healer := NewMeshHealer(MeshHealerConfig{
		Dir:             t.TempDir(),
		Backend:         backend,
		PlatformHealthy: func(context.Context) bool { return true },
		Reauth: func(context.Context) (string, error) {
			reauthCalls++
			return "hskey-fixture", nil
		},
		Jitter: noJitter,
		Now:    func() time.Time { return now },
	})

	healer.Tick(context.Background())
	now = now.Add(meshHealStaleAfter)
	healer.Tick(context.Background()) // Redial, then a refused Reauth

	if healer.mintedThisStreak {
		t.Fatal("busy reauth kept mintedThisStreak set without applying a key")
	}
	if !healer.reauthPendingUntil.IsZero() {
		t.Fatalf("busy reauth started a login grace: %s", healer.reauthPendingUntil)
	}
	if reauthCalls != 1 {
		t.Fatalf("reauth fetches = %d, want 1", reauthCalls)
	}
	if _, reauths := backend.counts(); reauths != 0 {
		t.Fatalf("busy reauth was applied: %d", reauths)
	}

	// With the other Start gone, the next attempt mints and applies the key.
	backend.busyErr = nil
	now = now.Add(meshHealRetryBase + time.Second)
	healer.Tick(context.Background())
	if reauthCalls != 2 {
		t.Fatalf("reauth fetches after busy = %d, want 2", reauthCalls)
	}
	if _, reauths := backend.counts(); reauths != 1 {
		t.Fatalf("retry reauths = %d, want 1", reauths)
	}
	if healer.reauthPendingUntil.IsZero() {
		t.Fatal("applied reauth did not start a login grace")
	}
}

// A TryReauth that times out may still have Start(AuthKey) running in the
// background, so the healer must start the login grace and not re-dial over it.
func TestMeshHealerReauthTimeoutStartsLoginGrace(t *testing.T) {
	now := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	backend := &busyReauthMeshBackend{
		fakeMeshBackend: &fakeMeshBackend{status: &ipnstate.Status{BackendState: "NeedsLogin"}},
		busyErr:         context.DeadlineExceeded,
	}
	healer := NewMeshHealer(MeshHealerConfig{
		Dir:             t.TempDir(),
		Backend:         backend,
		PlatformHealthy: func(context.Context) bool { return true },
		Reauth:          func(context.Context) (string, error) { return "hskey-fixture", nil },
		Jitter:          noJitter,
		Now:             func() time.Time { return now },
	})

	healer.Tick(context.Background())
	now = now.Add(meshHealStaleAfter)
	healer.Tick(context.Background()) // Redial, then a timed-out authkey login

	want := now.Add(meshHealReauthGrace)
	if !healer.reauthPendingUntil.Equal(want) {
		t.Fatalf("login grace ends %s, want %s", healer.reauthPendingUntil, want)
	}
	if healer.reauths != 1 {
		t.Fatalf("reauths = %d, want 1", healer.reauths)
	}

	// The next tick is past the retry backoff but inside the login grace; a
	// Redial here would restart the control client and discard the login.
	now = now.Add(meshHealRetryBase + time.Second)
	healer.Tick(context.Background())
	if redials, _ := backend.counts(); redials != 1 {
		t.Fatalf("redialed while the authkey login was in flight: %d", redials)
	}
}

// timeoutTryMeshBackend's TryRedial always ends on the tick deadline. launched
// says whether Start was invoked before it did.
type timeoutTryMeshBackend struct {
	*fakeMeshBackend
	launched bool
}

func (b *timeoutTryMeshBackend) TryRedial(ctx context.Context) (bool, error) {
	if b.launched {
		_ = b.Redial(ctx)
	}
	return b.launched, context.DeadlineExceeded
}

func (b *timeoutTryMeshBackend) TryReauth(ctx context.Context, key string) (bool, error) {
	return true, b.Reauth(ctx, key)
}

// A Redial whose Start keeps outliving the tick deadline is a real attempt
// each time. It must follow the backoff schedule up to the cap instead of
// being retried on every check tick, and it must not mint an authkey while
// the abandoned Start may still be running.
func TestMeshHealerTimedOutRedialFollowsBackoff(t *testing.T) {
	now := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	backend := &timeoutTryMeshBackend{
		fakeMeshBackend: &fakeMeshBackend{status: &ipnstate.Status{BackendState: "NeedsLogin"}},
		launched:        true,
	}
	reauthCalls := 0
	healer := NewMeshHealer(MeshHealerConfig{
		Dir:             t.TempDir(),
		Backend:         backend,
		PlatformHealthy: func(context.Context) bool { return true },
		Reauth: func(context.Context) (string, error) {
			reauthCalls++
			return "hskey-fixture", nil
		},
		Jitter: noJitter,
		Now:    func() time.Time { return now },
	})

	healer.Tick(context.Background())
	now = now.Add(meshHealStaleAfter)

	// Drive the healer on its real 30s cadence and record the backoff
	// interval after each attempt.
	var intervals []time.Duration
	var attemptTimes []time.Time
	end := now.Add(45 * time.Minute)
	for ; !now.After(end); now = now.Add(MeshHealCheckInterval) {
		before, _ := backend.counts()
		healer.Tick(context.Background())
		if after, _ := backend.counts(); after != before {
			intervals = append(intervals, healer.retryInterval)
			attemptTimes = append(attemptTimes, now)
		}
	}

	want := []time.Duration{
		meshHealRetryBase, 2 * meshHealRetryBase, 4 * meshHealRetryBase,
		8 * meshHealRetryBase, meshHealRetryMax, meshHealRetryMax,
	}
	if len(intervals) < len(want) {
		t.Fatalf("attempts = %d (intervals %v), want at least %d", len(intervals), intervals, len(want))
	}
	for i, w := range want {
		if intervals[i] != w {
			t.Fatalf("interval after attempt %d = %s, want %s (all: %v)", i+1, intervals[i], w, intervals)
		}
	}
	for i := 1; i < len(attemptTimes); i++ {
		gap := attemptTimes[i].Sub(attemptTimes[i-1])
		if gap < intervals[i-1] {
			t.Fatalf("attempt %d came %s after the previous one, inside the %s backoff", i+1, gap, intervals[i-1])
		}
	}
	// 45 minutes of 30s ticks would be 90 attempts without backoff.
	if len(intervals) > 8 {
		t.Fatalf("timed-out redial retried %d times in 45m: %v", len(intervals), intervals)
	}
	if healer.redials != len(intervals) {
		t.Fatalf("counted redials = %d, want %d", healer.redials, len(intervals))
	}
	if _, reauths := backend.counts(); reauthCalls != 0 || reauths != 0 {
		t.Fatalf("timed-out redial minted or applied an authkey: fetches=%d reauths=%d", reauthCalls, reauths)
	}
}

// A context that ended before Start was invoked made no attempt: it must not
// record one or advance the backoff.
func TestMeshHealerPreLaunchTimeoutPostponesRedial(t *testing.T) {
	now := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	backend := &timeoutTryMeshBackend{fakeMeshBackend: &fakeMeshBackend{status: runningOfflineStatus()}}
	healer := NewMeshHealer(MeshHealerConfig{
		Dir:             t.TempDir(),
		Backend:         backend,
		PlatformHealthy: func(context.Context) bool { return true },
		Jitter:          noJitter,
		Now:             func() time.Time { return now },
	})

	healer.Tick(context.Background())
	now = now.Add(meshHealStaleAfter)
	healer.Tick(context.Background())
	if !healer.lastAttempt.IsZero() || healer.retryInterval != 0 || healer.redials != 0 {
		t.Fatalf("pre-launch timeout recorded an attempt: lastAttempt=%s interval=%s redials=%d",
			healer.lastAttempt, healer.retryInterval, healer.redials)
	}
}

// A backward clock step must not leave a future map update in the marker where
// it could make a dead worker look connected after a status-unavailable tick.
func TestMeshHealerBackwardClockStepDropsFutureMapUpdate(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	now := base
	backend := &fakeMeshBackend{status: runningOnlineStatus()}
	healer := NewMeshHealer(MeshHealerConfig{
		Dir:     dir,
		Backend: backend,
		Jitter:  noJitter,
		Now:     func() time.Time { return now },
	})

	healer.Tick(context.Background())
	if marker := LoadMeshSessionMarker(dir); MeshControlStateFor(marker, now) != MeshControlConnected {
		t.Fatalf("baseline marker not connected: %+v", marker)
	}

	// The clock steps backwards; the local API is briefly unavailable.
	now = base.Add(-time.Hour)
	backend.mu.Lock()
	backend.status = nil
	backend.statusErr = errors.New("local api unavailable")
	backend.mu.Unlock()
	healer.Tick(context.Background())

	marker := LoadMeshSessionMarker(dir)
	if marker == nil || !marker.StatusUnavailable {
		t.Fatalf("marker did not record unavailable status: %+v", marker)
	}
	if marker.LastMapUpdateAt.Sub(marker.LastCheckAt) > meshSessionMarkerClockSkew {
		t.Fatalf("marker kept a future map update: %+v", marker)
	}
	if got := MeshControlStateFor(marker, now); got != MeshControlUnknown {
		t.Fatalf("unavailable marker state = %q, want unknown", got)
	}

	// The backend answers again at the stepped-back clock. The old future map
	// update must not be carried forward as a fresh one, and a real healthy
	// sample must recover the marker.
	backend.mu.Lock()
	backend.status = runningOnlineStatus()
	backend.statusErr = nil
	backend.mu.Unlock()
	now = now.Add(MeshHealCheckInterval)
	healer.Tick(context.Background())
	marker = LoadMeshSessionMarker(dir)
	if marker.LastMapUpdateAt.Sub(marker.LastCheckAt) > meshSessionMarkerClockSkew {
		t.Fatalf("healthy tick carried a future map update: %+v", marker)
	}
	if got := MeshControlStateFor(marker, now); got != MeshControlConnected {
		t.Fatalf("healthy marker state = %q, want connected (%+v)", got, marker)
	}
}

func TestRecordMeshSessionObservationFileMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file modes")
	}
	dir := t.TempDir()
	now := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	if err := RecordMeshSessionObservation(dir, MeshSessionMarker{LastCheckAt: now, LastMapUpdateAt: now}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, meshSessionMarkerFile))
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Fatalf("marker mode = %o, want 644", got)
	}
}

func TestMeshHealerStopJoinsLoopAndWritesNoMarker(t *testing.T) {
	dir := t.TempDir()
	entered := make(chan struct{})
	var once sync.Once
	healer := StartMeshHealer(context.Background(), MeshHealerConfig{
		Dir: dir,
		Observe: func(ctx context.Context) (*ipnstate.Status, error) {
			once.Do(func() { close(entered) })
			<-ctx.Done()
			// Return late, as a slow LocalAPI call would.
			time.Sleep(200 * time.Millisecond)
			return nil, ctx.Err()
		},
		CheckInterval: time.Hour,
		TickTimeout:   time.Minute,
	})

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("healer never observed")
	}
	if !healer.Stop() {
		t.Fatal("Stop timed out")
	}
	select {
	case <-healer.done:
	default:
		t.Fatal("Stop returned before the healer loop exited")
	}

	assertNoMarker := func() {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("healer wrote %d file(s) after stop, first %q", len(entries), entries[0].Name())
		}
	}
	assertNoMarker()
	time.Sleep(100 * time.Millisecond)
	assertNoMarker()
	if !healer.Stop() {
		t.Fatal("second Stop timed out")
	}
}

func TestMeshHealerStopDuringRedialMakesNoFurtherCalls(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	var calls sync.Mutex
	clockCalls := 0
	now := func() time.Time {
		calls.Lock()
		defer calls.Unlock()
		clockCalls++
		// Each tick advances past the stale window.
		return base.Add(time.Duration(clockCalls) * 2 * meshHealStaleAfter)
	}

	redialEntered := make(chan struct{})
	releaseRedial := make(chan struct{})
	backend := &fakeMeshBackend{status: expiredKeyStatus(), redialErr: errors.New("control unavailable")}
	var enteredOnce sync.Once
	backend.redialFn = func() {
		// Like the TUN backend's Start, this ignores the context.
		enteredOnce.Do(func() { close(redialEntered) })
		<-releaseRedial
	}
	var fetches sync.Mutex
	reauthCalls := 0
	healer := StartMeshHealer(context.Background(), MeshHealerConfig{
		Dir:     dir,
		Backend: backend,
		Reauth: func(context.Context) (string, error) {
			fetches.Lock()
			defer fetches.Unlock()
			reauthCalls++
			return "hskey-fixture", nil
		},
		Now:           now,
		CheckInterval: 10 * time.Millisecond,
	})

	select {
	case <-redialEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("healer never re-dialed")
	}
	before, err := os.ReadFile(filepath.Join(dir, meshSessionMarkerFile))
	if err != nil {
		t.Fatalf("marker before stop: %v", err)
	}
	if healer.Stop() {
		t.Fatal("Stop reported a clean exit while Redial was still blocked")
	}
	close(releaseRedial)
	select {
	case <-healer.done:
	case <-time.After(5 * time.Second):
		t.Fatal("healer loop did not exit after Redial returned")
	}

	fetches.Lock()
	gotFetches := reauthCalls
	fetches.Unlock()
	if _, reauths := backend.counts(); gotFetches != 0 || reauths != 0 {
		t.Fatalf("stopped healer kept recovering: reauthFetches=%d reauths=%d", gotFetches, reauths)
	}
	after, err := os.ReadFile(filepath.Join(dir, meshSessionMarkerFile))
	if err != nil {
		t.Fatalf("marker after stop: %v", err)
	}
	if string(after) != string(before) {
		t.Fatal("stopped healer rewrote the marker")
	}
}

func TestMeshHealerTickIsBoundedWhenObserveBlocks(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	const testTimeout = 50 * time.Millisecond
	healer := NewMeshHealer(MeshHealerConfig{
		Dir: dir,
		Observe: func(ctx context.Context) (*ipnstate.Status, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
		Now:         func() time.Time { return now },
		TickTimeout: testTimeout,
	})

	start := time.Now()
	healer.Tick(context.Background())
	elapsed := time.Since(start)
	if elapsed > testTimeout+time.Second {
		t.Fatalf("Tick blocked for %s, want <= %s", elapsed, testTimeout+time.Second)
	}
}

func TestStartMeshHealerWritesMarkerAndStops(t *testing.T) {
	dir := t.TempDir()
	backend := &fakeMeshBackend{status: runningOnlineStatus()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	StartMeshHealer(ctx, MeshHealerConfig{
		Dir:           dir,
		Backend:       backend,
		CheckInterval: 10 * time.Millisecond,
	})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		marker := LoadMeshSessionMarker(dir)
		if meshControlStateForTest(marker) == MeshControlConnected {
			cancel()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("healer did not write a connected marker")
}

func meshControlStateForTest(marker *MeshSessionMarker) MeshControlState {
	return MeshControlStateFor(marker, time.Now())
}

func TestMeshHealerSelfHealsAfterControlOutageWithinTwoMinutes(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 10, 27, 20, 15, 0, 0, time.UTC)
	backend := &fakeMeshBackend{status: runningOfflineStatus(), redialErr: errors.New("control unavailable")}
	healer := NewMeshHealer(MeshHealerConfig{
		Dir:     dir,
		Backend: backend,
		Now:     func() time.Time { return now },
	})

	// Control plane goes away.
	healer.Tick(context.Background())
	outageStart := now
	for i := 0; i < 4; i++ {
		now = now.Add(MeshHealCheckInterval)
		healer.Tick(context.Background())
		if redials, _ := backend.counts(); redials > 0 {
			break
		}
	}
	redials, _ := backend.counts()
	if redials == 0 {
		t.Fatal("node never re-dialed a stuck control session")
	}
	if elapsed := now.Sub(outageStart); elapsed > 2*time.Minute {
		t.Fatalf("self-heal took %s, want within 2m", elapsed)
	}

	// Control plane comes back; the next healthy sample recovers and resets
	// the stale window and backoff.
	backend.setStatus(runningOnlineStatus())
	now = now.Add(MeshHealCheckInterval)
	healer.Tick(context.Background())
	if !healer.unhealthyFrom.IsZero() || healer.retryInterval != 0 {
		t.Fatalf("healer did not recover: unhealthyFrom=%s interval=%s", healer.unhealthyFrom, healer.retryInterval)
	}
	marker := LoadMeshSessionMarker(dir)
	if got := MeshControlStateFor(marker, now); got != MeshControlConnected {
		t.Fatalf("marker state after recovery = %q, want connected (%+v)", got, marker)
	}
}
