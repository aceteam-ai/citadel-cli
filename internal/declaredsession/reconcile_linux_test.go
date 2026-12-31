//go:build linux

package declaredsession

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

type reconcileFixture struct {
	*fakeHost
	r     *Reconciler
	clock time.Time
	log   []string
}

// raceManager changes durable input after the reconciler's observation but
// before its action. The Manager must recheck it under the operation guard.
type raceManager struct {
	*Manager
	afterObserve func()
}

func (m *raceManager) Observe(ctx context.Context, d Declaration) (ManagedStatus, error) {
	status, err := m.Manager.Observe(ctx, d)
	if m.afterObserve != nil {
		m.afterObserve()
		m.afterObserve = nil
	}
	return status, err
}

func newReconcileFixture(t *testing.T, yaml string) *reconcileFixture {
	f := &reconcileFixture{fakeHost: newFakeHost(t, yaml), clock: time.Now()}
	f.r = NewReconciler(f.manager, func(format string, args ...any) { f.log = append(f.log, fmt.Sprintf(format, args...)) })
	f.r.now = func() time.Time { return f.clock }
	return f
}

func (f *reconcileFixture) pass(after time.Duration) {
	f.clock = f.clock.Add(after)
	f.r.Pass(context.Background())
}

func (f *reconcileFixture) state() string { return f.r.reported["fixture"] }

func TestReconcileStartsOnceAcrossWorkerRestart(t *testing.T) {
	f := newReconcileFixture(t, hostYAML)
	for range 4 {
		f.pass(time.Hour)
	}
	holder := f.live.Holder
	f.r = NewReconciler(f.manager, func(string, ...any) {}) // a new worker
	f.r.Pass(context.Background())
	if f.launches != 1 || f.live.Holder != holder || f.state() != "running" {
		t.Fatal("worker restart disturbed the holder", f.launches, f.state())
	}
	f.powerLoss()
	f.r = NewReconciler(f.manager, func(string, ...any) {})
	f.r.Pass(context.Background())
	if f.launches != 2 || f.state() != "running" {
		t.Fatal("reboot did not recreate the session", f.launches, f.state())
	}
}

func TestReconcileInvalidConfigTouchesNothing(t *testing.T) {
	f := newReconcileFixture(t, hostYAML)
	f.pass(0)
	f.edit("sessions: [broken")
	f.pass(time.Hour)
	if f.live == nil || f.stops != 0 || f.launches != 1 || f.r.reported[""] != "config_error" || len(f.r.lastGood.Sessions) != 1 {
		t.Fatal("invalid configuration changed a session", f.r.reported)
	}
	f.edit(hostYAML)
	f.pass(0)
	if f.r.reported[""] != "" || f.launches != 1 {
		t.Fatal("configuration did not recover")
	}
}

func TestReconcileReportsDriftAndOutdatedWithoutRestart(t *testing.T) {
	f := newReconcileFixture(t, hostYAML)
	f.pass(0)
	f.manager.version = "v2"
	f.pass(time.Hour)
	if f.state() != "holder_outdated" {
		t.Fatal(f.state())
	}
	f.edit(strings.Replace(hostYAML, "/tmp", "/", 1))
	f.pass(time.Hour)
	if f.state() != "config_drift" || f.launches != 1 || f.live == nil {
		t.Fatal(f.state(), f.launches)
	}
	f.edit("sessions: []\n") // removal is not a stop request
	f.pass(time.Hour)
	if f.live == nil || f.stops != 0 {
		t.Fatal("removed declaration stopped its holder")
	}
}

func TestReconcileCleanExitStaysDown(t *testing.T) {
	f := newReconcileFixture(t, hostYAML)
	f.pass(0)
	f.marker("")
	f.end("stopped_clean")
	f.powerLoss()
	for range 3 {
		f.pass(time.Hour)
	}
	if f.launches != 1 || f.state() != "stopped_clean" {
		t.Fatal("clean exit came back", f.launches, f.state())
	}
}

func TestReconcileDisableAndReenable(t *testing.T) {
	f := newReconcileFixture(t, hostYAML)
	f.pass(0)
	f.edit(hostYAML + "    enabled: false\n")
	f.pass(0)
	if f.live != nil || f.state() != "disabled" {
		t.Fatal("disabled session still runs", f.state())
	}
	f.edit(hostYAML)
	f.pass(0)
	if f.live == nil || f.launches != 2 {
		t.Fatal("re-enabled session stayed down", f.state())
	}
}

func TestReconcileBacksOffFailuresAndShortLives(t *testing.T) {
	f := newReconcileFixture(t, hostYAML)
	f.launch = func() (int, error) { return 0, ErrManager }
	for range 3 {
		f.pass(0)
	}
	if f.launches != 1 || f.r.retryDue() {
		t.Fatal("failed start retried without a delay", f.launches)
	}
	f.clock = f.clock.Add(retryMinimum)
	if !f.r.retryDue() {
		t.Fatal("failed start has no due retry")
	}
	f.pass(0)
	f.pass(retryMinimum)
	if f.launches != 2 {
		t.Fatal("delay did not grow", f.launches)
	}
	f.launch = nil
	f.pass(retryMaximum)
	f.pass(0)
	if f.state() != "running" || f.launches != 3 {
		t.Fatal(f.state(), f.launches)
	}
	f.end("error")
	f.pass(0) // observed running in between, still inside the delay
	if f.launches != 3 {
		t.Fatal("a holder that died at once was relaunched at once")
	}
	f.pass(retryMaximum)
	if f.launches != 4 || len(f.log) > 8 {
		t.Fatal(f.launches, f.log)
	}
}

func TestReconcileLostHolderIsReported(t *testing.T) {
	f := newReconcileFixture(t, hostYAML)
	f.pass(0)
	f.live = nil
	for range 3 {
		f.pass(time.Hour)
	}
	if f.launches != 1 || f.stops != 0 || f.state() != "holder_lost" {
		t.Fatal(f.launches, f.stops, f.state())
	}
}

func TestReconcileFingerprintSeesConfigAndHolderEvents(t *testing.T) {
	f := newReconcileFixture(t, hostYAML)
	f.pass(0)
	before := f.r.fingerprint()
	if before != f.r.fingerprint() {
		t.Fatal("fingerprint is not stable")
	}
	f.end("stopped")
	after := f.r.fingerprint()
	if before == after {
		t.Fatal("holder event was not seen")
	}
	f.edit(hostYAML + "    enabled: false\n")
	if after == f.r.fingerprint() {
		t.Fatal("configuration edit was not seen")
	}
}

func TestReconcileRacesOperatorAndEdits(t *testing.T) {
	f := newReconcileFixture(t, hostYAML)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 20 {
			_, _ = f.manager.Start(context.Background(), "fixture")
			_, _ = f.manager.Inventory(context.Background())
		}
	}()
	for range 20 {
		f.pass(time.Hour) // the fake launch fails the test on a duplicate holder
	}
	<-done
	f.pass(time.Hour)
	if f.launches != 1 || f.state() != "running" {
		t.Fatal(f.launches, f.state())
	}
}

func TestReconcileMarkerAppearsAfterObservation(t *testing.T) {
	h := newFakeHost(t, hostYAML)
	if _, err := h.ensure(); err != nil {
		t.Fatal(err)
	}
	h.end("stopped")
	manager := &raceManager{Manager: h.manager, afterObserve: func() { h.marker("") }}
	r := newReconciler(manager, h.manager.store.LoadConfig, h.manager.store.NodeDir(), func(string, ...any) {})
	r.Pass(context.Background())
	if h.launches != 1 {
		t.Fatal("late stop marker did not veto unattended start")
	}
	if _, present, err := h.session.ReadStopMarker(); err != nil || !present {
		t.Fatal("late stop marker was cleared", err)
	}
}

func TestReconcileReenabledAfterObservation(t *testing.T) {
	h := newFakeHost(t, hostYAML)
	if _, err := h.ensure(); err != nil {
		t.Fatal(err)
	}
	h.edit(hostYAML + "    enabled: false\n")
	manager := &raceManager{Manager: h.manager, afterObserve: func() { h.edit(hostYAML) }}
	r := newReconciler(manager, h.manager.store.LoadConfig, h.manager.store.NodeDir(), func(string, ...any) {})
	r.Pass(context.Background())
	if h.live == nil || h.stops != 0 {
		t.Fatal("re-enabled session was stopped")
	}
	if _, present, err := h.session.ReadStopMarker(); err != nil || present {
		t.Fatal("re-enabled session gained a stop marker", err)
	}
}
