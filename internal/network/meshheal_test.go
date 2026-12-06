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
	// never mint or apply an authkey.
	for i := 0; i < 20; i++ {
		healer.Tick(context.Background())
		now = now.Add(MeshHealCheckInterval)
	}
	redials, reauths := backend.counts()
	if redials < 1 {
		t.Fatalf("redials = %d, want >= 1", redials)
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

func TestMeshHealerSuccessfulRedialNeverMints(t *testing.T) {
	now := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	backend := &fakeMeshBackend{status: runningOfflineStatus()}
	// Even if the backend reports NeedsLogin right after a successful Redial,
	// the healer must not fetch an authkey: only a failed Redial may.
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
		t.Fatalf("successful redial fetched an authkey: reauthFetches=%d reauths=%d", reauthCalls, reauths)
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
