package declaredsession

import (
	"context"
	"errors"
	"sync"
	"testing"
)

type fakeHostManager struct {
	mu       sync.Mutex
	statuses map[string]ManagedStatus
	order    []string
	failing  map[string]bool
	starts   map[string]int
	stops    map[string]int
}

func newFakeHostManager() *fakeHostManager {
	return &fakeHostManager{statuses: map[string]ManagedStatus{}, failing: map[string]bool{}, starts: map[string]int{}, stops: map[string]int{}}
}

func (f *fakeHostManager) set(status ManagedStatus, failing bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.statuses[status.Name]; !ok {
		f.order = append(f.order, status.Name)
	}
	f.statuses[status.Name], f.failing[status.Name] = status, failing
}

func (f *fakeHostManager) Inventory(context.Context) ([]ManagedStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []ManagedStatus
	var err error
	for _, name := range f.order {
		out = append(out, f.statuses[name])
		if f.failing[name] {
			err = errors.Join(err, ErrManager)
		}
	}
	return out, err
}

func (f *fakeHostManager) Start(_ context.Context, name string) (ManagedStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts[name]++
	status := ManagedStatus{Name: name, Classification: "running", State: State{Phase: "running", Holder: liveHolder("boot-now")}}
	f.statuses[name] = status
	return status, nil
}

func (f *fakeHostManager) Stop(_ context.Context, name string) (ManagedStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops[name]++
	status := ManagedStatus{Name: name, Classification: "stopped", StopMarker: true, State: State{Phase: "stopped"}}
	f.statuses[name] = status
	return status, nil
}

func (f *fakeHostManager) counts(name string) (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts[name], f.stops[name]
}

func liveHolder(boot string) ProcessIdentity {
	return ProcessIdentity{PID: 4242, StartTicks: 7, UID: 1000, BootID: boot}
}

func hostDecl(name string, enabled bool, policy string) Declaration {
	d := defaultDeclaration()
	d.Name, d.Enabled, d.Command, d.Cwd = name, enabled, []string{"/bin/true"}, "/tmp"
	d.Restart.Policy = policy
	return d
}

func newTestReconciler(manager HostLifecycle, decls ...Declaration) (*HostReconciler, *error) {
	var loadErr error
	r := &HostReconciler{
		Manager:     manager,
		CurrentBoot: func() string { return "boot-now" },
		Load: func() (Snapshot, error) {
			if loadErr != nil {
				return Snapshot{}, loadErr
			}
			return Snapshot{Sessions: decls}, nil
		},
	}
	return r, &loadErr
}

func TestHostReconcileStartsMissingEnabledHolderExactlyOnce(t *testing.T) {
	manager := newFakeHostManager()
	manager.set(ManagedStatus{Name: "alpha", Classification: "not_started"}, false)
	r, _ := newTestReconciler(manager, hostDecl("alpha", true, "on-failure"))
	for i := 0; i < 3; i++ {
		r.Pass(context.Background())
	}
	if starts, stops := manager.counts("alpha"); starts != 1 || stops != 0 {
		t.Fatalf("starts=%d stops=%d, want exactly one start", starts, stops)
	}
}

func TestHostReconcileConcurrentPassesStartOnce(t *testing.T) {
	manager := newFakeHostManager()
	manager.set(ManagedStatus{Name: "alpha", Classification: "not_started"}, false)
	r, _ := newTestReconciler(manager, hostDecl("alpha", true, "always"))
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.Pass(context.Background())
			_ = r.Last()
		}()
	}
	wg.Wait()
	if starts, _ := manager.counts("alpha"); starts != 1 {
		t.Fatalf("starts=%d, want 1", starts)
	}
}

func TestHostReconcileConfigErrorKeepsLastKnownGoodAndActsOnNothing(t *testing.T) {
	manager := newFakeHostManager()
	manager.set(ManagedStatus{Name: "alpha", Classification: "running", State: State{Phase: "running", Holder: liveHolder("boot-now")}}, false)
	r, loadErr := newTestReconciler(manager, hostDecl("alpha", true, "on-failure"))
	good := r.Pass(context.Background())
	*loadErr = ErrConfig
	// Even a state that would otherwise be acted on is untouched while the
	// configuration is unreadable.
	manager.set(ManagedStatus{Name: "alpha", Classification: "not_started"}, false)
	pass := r.Pass(context.Background())
	if !errors.Is(pass.ConfigError, ErrConfig) {
		t.Fatalf("config error = %v", pass.ConfigError)
	}
	if len(pass.Outcomes) != 1 || pass.Outcomes[0] != good.Outcomes[0] {
		t.Fatalf("outcomes = %+v, want last-known-good %+v", pass.Outcomes, good.Outcomes)
	}
	if starts, stops := manager.counts("alpha"); starts != 0 || stops != 0 {
		t.Fatalf("starts=%d stops=%d during config error", starts, stops)
	}
}

func TestHostReconcileLeavesDriftOutdatedAndCleanExitAlone(t *testing.T) {
	cases := []ManagedStatus{
		{Name: "drift", Classification: "config_drift", State: State{Phase: "running", Holder: liveHolder("boot-now")}},
		{Name: "outdated", Classification: "holder_outdated", State: State{Phase: "running", Holder: liveHolder("boot-now")}},
		{Name: "clean", Classification: "stopped_clean", StopMarker: true, State: State{Phase: "stopped_clean", Holder: liveHolder("boot-old")}},
		{Name: "operator", Classification: "stopped", StopMarker: true, State: State{Phase: "stopped", Holder: liveHolder("boot-old")}},
		{Name: "conflict", Classification: "config_conflict", StopMarker: true, State: State{Phase: "stopped_clean"}},
		{Name: "crash", Classification: "error", State: State{Phase: "error", Holder: liveHolder("boot-old")}},
	}
	manager := newFakeHostManager()
	var decls []Declaration
	for _, status := range cases {
		manager.set(status, false)
		decls = append(decls, hostDecl(status.Name, true, "on-failure"))
	}
	r, _ := newTestReconciler(manager, decls...)
	r.Pass(context.Background())
	for _, status := range cases {
		if starts, stops := manager.counts(status.Name); starts != 0 || stops != 0 {
			t.Errorf("%s: starts=%d stops=%d, want untouched", status.Name, starts, stops)
		}
	}
}

func TestHostReconcileHolderLostNeverDoubleSpawns(t *testing.T) {
	manager := newFakeHostManager()
	manager.set(ManagedStatus{Name: "lost", Classification: "holder_lost", State: State{Phase: "running", Holder: liveHolder("boot-now")}}, true)
	manager.set(ManagedStatus{Name: "fresh", Classification: "not_started"}, false)
	r, _ := newTestReconciler(manager, hostDecl("lost", true, "always"), hostDecl("fresh", true, "always"))
	pass := r.Pass(context.Background())
	if starts, _ := manager.counts("lost"); starts != 0 {
		t.Fatalf("holder_lost was started %d times", starts)
	}
	if starts, _ := manager.counts("fresh"); starts != 1 {
		t.Fatalf("a sibling's failure blocked a healthy start: %d", starts)
	}
	if pass.Outcomes[0].Err == nil || pass.Outcomes[0].Classification != "holder_lost" {
		t.Fatalf("holder_lost not reported: %+v", pass.Outcomes[0])
	}
}

func TestHostReconcileStopsOnlyExplicitlyDisabledLiveHolder(t *testing.T) {
	manager := newFakeHostManager()
	manager.set(ManagedStatus{Name: "off", Classification: "config_drift", State: State{Phase: "running", Holder: liveHolder("boot-now")}}, false)
	manager.set(ManagedStatus{Name: "on", Classification: "running", State: State{Phase: "running", Holder: liveHolder("boot-now")}}, false)
	manager.set(ManagedStatus{Name: "idle", Classification: "disabled"}, false)
	r, _ := newTestReconciler(manager, hostDecl("off", false, "always"), hostDecl("on", true, "always"), hostDecl("idle", false, "always"))
	r.Pass(context.Background())
	r.Pass(context.Background())
	for name, wantStops := range map[string]int{"off": 1, "on": 0, "idle": 0} {
		if starts, stops := manager.counts(name); starts != 0 || stops != wantStops {
			t.Errorf("%s: starts=%d stops=%d, want stops=%d", name, starts, stops, wantStops)
		}
	}
}

func TestHostReconcileRecreatesSignalledHolders(t *testing.T) {
	stopped := func(name, boot string) ManagedStatus {
		return ManagedStatus{Name: name, Classification: "stopped", State: State{Phase: "stopped", Holder: liveHolder(boot)}}
	}
	manager := newFakeHostManager()
	manager.set(stopped("always-same-boot", "boot-now"), false)
	manager.set(stopped("never-same-boot", "boot-now"), false)
	manager.set(stopped("never-after-reboot", "boot-old"), false)
	manager.set(stopped("disabled-after-reboot", "boot-old"), false)
	r, _ := newTestReconciler(manager,
		hostDecl("always-same-boot", true, "on-failure"),
		hostDecl("never-same-boot", true, "never"),
		hostDecl("never-after-reboot", true, "never"),
		hostDecl("disabled-after-reboot", false, "always"),
	)
	r.Pass(context.Background())
	for name, want := range map[string]int{"always-same-boot": 1, "never-same-boot": 0, "never-after-reboot": 1, "disabled-after-reboot": 0} {
		if starts, _ := manager.counts(name); starts != want {
			t.Errorf("%s: starts=%d, want %d", name, starts, want)
		}
	}
}

func TestHostReconcileSkipsContainerDeclarations(t *testing.T) {
	d := hostDecl("boxed", true, "always")
	d.Runtime = &RuntimeSpec{Kind: RuntimeContainer, Image: "example.invalid/x@sha256:" + "0000000000000000000000000000000000000000000000000000000000000000", Size: "small", OnBoot: "resume"}
	manager := newFakeHostManager()
	r, _ := newTestReconciler(manager, d)
	if pass := r.Pass(context.Background()); len(pass.Outcomes) != 0 {
		t.Fatalf("container declaration reached the host reconciler: %+v", pass.Outcomes)
	}
}
