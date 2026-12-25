package cirunner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func celsius(v float64) *float64 { return &v }

func provisionedState() ProvisionState { return ProvisionState{Status: ProvisionReady} }

func TestParsePolicyThermalGuard(t *testing.T) {
	p, err := ParsePolicy(policyConfig(map[string]string{KeyGuards: `{"thermal":{"cpu_max_c":85,"cpu_resume_c":70,"gpu_max_c":83,"gpu_resume_c":70,"required":true}}`}))
	if err != nil {
		t.Fatal(err)
	}
	if p.Thermal == nil || p.Thermal.CPUMax != 85 || p.Thermal.CPUResume != 70 || p.Thermal.GPUMax != 83 || !p.Thermal.Required {
		t.Fatalf("thermal guard: %+v", p.Thermal)
	}
	if p, err := ParsePolicy(policyConfig(nil)); err != nil || p.Thermal != nil {
		t.Fatalf("no guard: %+v %v", p.Thermal, err)
	}
	for _, bad := range []string{
		`{"thermal":{"cpu_max_c":85,"cpu_resume_c":85}}`,
		`{"thermal":{"cpu_max_c":85,"cpu_resume_c":90}}`,
		`{"thermal":{"cpu_max_c":200,"cpu_resume_c":70}}`,
		`{"thermal":{"cpu_max_c":0,"cpu_resume_c":70}}`,
		`{"thermal":{"gpu_max_c":83,"gpu_resume_c":70,"required":true}}`,
	} {
		if _, err := ParsePolicy(policyConfig(map[string]string{KeyGuards: bad})); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestThermalGuardHysteresis(t *testing.T) {
	g := &ThermalGuard{CPUMax: 85, CPUResume: 70, GPUMax: 83, GPUResume: 70}
	var s thermalState
	t0 := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	step := func(i int, cpu, gpu *float64) thermalVerdict {
		return s.evaluate(g, ThermalReading{CPUCelsius: cpu, GPUCelsius: gpu}, t0.Add(time.Duration(i)*time.Second))
	}
	if v := step(0, celsius(60), nil); v.paused || v.refuse {
		t.Fatal("cool node paused")
	}
	// A GPU guard on a GPU-less node must not trip or block anything.
	if v := step(1, nil, nil); v.paused || v.refuse {
		t.Fatal("missing readings paused an unpaused guard")
	}
	v := step(2, celsius(86), nil)
	if !v.paused || v.reason.Guard != GuardThermal || v.reason.Reading != "cpu 86C" || !v.reason.Since.Equal(t0.Add(2*time.Second)) {
		t.Fatalf("hot cpu: %+v %+v", v, v.reason)
	}
	// Between resume and max: still paused, since unchanged.
	if v := step(3, celsius(75), nil); !v.paused || !v.reason.Since.Equal(t0.Add(2*time.Second)) {
		t.Fatal("warm cpu lifted the pause")
	}
	// A missing reading never counts as cool for the sensor that tripped.
	if v := step(4, nil, nil); !v.paused {
		t.Fatal("missing cpu reading lifted the pause")
	}
	if v := step(5, celsius(65), nil); !v.paused {
		t.Fatal("one cool reading lifted the pause")
	}
	if v := step(6, nil, nil); !v.paused {
		t.Fatal("cool run must be consecutive")
	}
	step(7, celsius(65), nil)
	if v := step(8, celsius(64), nil); v.paused {
		t.Fatal("two cool readings did not lift the pause")
	}
	if v := step(9, celsius(60), celsius(90)); !v.paused || v.reason.Reading != "gpu 90C" {
		t.Fatalf("hot gpu: %+v", v.reason)
	}
}

func TestThermalGuardRequiredSensor(t *testing.T) {
	var s thermalState
	v := s.evaluate(&ThermalGuard{CPUMax: 85, CPUResume: 70, Required: true}, ThermalReading{}, time.Now())
	if !v.refuse || v.reason.Reading != ThermalSensorUnavailable {
		t.Fatalf("required sensor missing: %+v", v)
	}
	v = s.evaluate(&ThermalGuard{CPUMax: 85, CPUResume: 70}, ThermalReading{}, time.Now())
	if v.refuse || v.paused {
		t.Fatal("optional guard acted on an absent reading")
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestReadCPUPackageTemp(t *testing.T) {
	root := t.TempDir()
	if _, ok := ReadCPUPackageTemp(root); ok {
		t.Fatal("read a temperature from an empty tree")
	}
	writeFile(t, filepath.Join(root, "class/thermal/thermal_zone0/type"), "acpitz\n")
	writeFile(t, filepath.Join(root, "class/thermal/thermal_zone0/temp"), "99000\n")
	writeFile(t, filepath.Join(root, "class/hwmon/hwmon1/name"), "k10temp\n")
	writeFile(t, filepath.Join(root, "class/hwmon/hwmon1/temp1_input"), "61250\n")
	if v, ok := ReadCPUPackageTemp(root); !ok || v != 61.25 {
		t.Fatalf("hwmon fallback: %v %v", v, ok)
	}
	writeFile(t, filepath.Join(root, "class/thermal/thermal_zone1/type"), "x86_pkg_temp\n")
	writeFile(t, filepath.Join(root, "class/thermal/thermal_zone1/temp"), "72000\n")
	if v, ok := ReadCPUPackageTemp(root); !ok || v != 72 {
		t.Fatalf("package zone: %v %v", v, ok)
	}
	writeFile(t, filepath.Join(root, "class/thermal/thermal_zone1/temp"), "-5\n")
	writeFile(t, filepath.Join(root, "class/hwmon/hwmon1/temp1_input"), "garbage\n")
	if _, ok := ReadCPUPackageTemp(root); ok {
		t.Fatal("implausible readings accepted")
	}
}

// thermalSupervisor is an in-memory supervisor for controller guard tests.
type thermalSupervisor struct {
	mu      sync.Mutex
	slots   []SlotStatus
	armed   int
	retired []string
}

func (f *thermalSupervisor) Call(ctx context.Context, req Request) (Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch req.Op {
	case OpArm:
		f.armed++
		f.slots = append(f.slots, SlotStatus{ID: req.Arm.SlotID, State: SlotIdle, RunnerID: req.Arm.RunnerID, PolicyHash: req.Arm.PolicyHash})
	case OpRetire:
		f.retired = append(f.retired, req.SlotID)
		var keep []SlotStatus
		for _, s := range f.slots {
			if s.ID != req.SlotID {
				keep = append(keep, s)
			}
		}
		f.slots = keep
	}
	st := &SupervisorStatus{Ready: true, MaxSlots: 4, SlotsRoot: "/srv/ci", Slots: append([]SlotStatus(nil), f.slots...)}
	return Response{OK: true, Status: st}, nil
}

type thermalBroker struct {
	mu       sync.Mutex
	mints    int
	releases []string
}

func (b *thermalBroker) Mint(ctx context.Context, req MintRequest) (MintResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.mints++
	return MintResult{RunnerID: int64(b.mints), RunnerName: "r-" + req.SlotID, JITConfig: NewSecret("synthetic")}, nil
}

func (b *thermalBroker) Release(ctx context.Context, id int64, reason string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.releases = append(b.releases, reason)
	return nil
}

func TestControllerThermalPauseRetiresIdleAndResumes(t *testing.T) {
	sup := &thermalSupervisor{}
	broker := &thermalBroker{}
	var cpu *float64
	pol, err := ParsePolicy(policyConfig(map[string]string{KeyMaxJobs: "2", KeyGuards: `{"thermal":{"cpu_max_c":85,"cpu_resume_c":70}}`}))
	if err != nil {
		t.Fatal(err)
	}
	ids := 0
	ctl, err := NewController(ControllerConfig{
		Desired:      func() Desired { return Desired{Present: true, Policy: pol} },
		Broker:       broker,
		Supervisor:   sup,
		Provisioning: provisionedState,
		Temperatures: func(g ThermalGuard) ThermalReading { return ThermalReading{CPUCelsius: cpu} },
		NewSlotID:    func() string { ids++; return strings.Repeat("a", 7) + string(rune('0'+ids)) },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	cpu = celsius(60)
	ctl.Tick(ctx)
	if sup.armed != 1 {
		t.Fatalf("cool node did not arm, armed=%d", sup.armed)
	}
	// A busy slot keeps running through a pause; the idle one goes back.
	now := time.Now()
	sup.mu.Lock()
	sup.slots[0].StartedAt = &now
	sup.mu.Unlock()
	ctl.Tick(ctx)
	if sup.armed != 2 {
		t.Fatalf("second slot not armed, armed=%d", sup.armed)
	}

	cpu = celsius(90)
	ctl.Tick(ctx)
	s := ctl.Snapshot()
	if s.State != StatePaused || len(s.PauseReasons) != 1 || s.PauseReasons[0].Reading != "cpu 90C" {
		t.Fatalf("hot node not paused: %+v", s)
	}
	if len(sup.retired) != 1 || len(sup.slots) != 1 || sup.slots[0].StartedAt == nil {
		t.Fatalf("pause must retire only the idle slot: retired=%v slots=%+v", sup.retired, sup.slots)
	}
	if len(broker.releases) != 1 || broker.releases[0] != "thermal_pause" {
		t.Fatalf("idle registration not released: %v", broker.releases)
	}
	sup.mu.Lock()
	sup.slots = nil // the busy job finished
	sup.mu.Unlock()
	cpu = celsius(65)
	ctl.Tick(ctx)
	if sup.armed != 2 || ctl.Snapshot().State != StatePaused {
		t.Fatal("one cool reading resumed the role")
	}
	ctl.Tick(ctx)
	if sup.armed != 3 || ctl.Snapshot().State != StateActive || ctl.Snapshot().PauseReasons != nil {
		t.Fatalf("did not resume after two cool readings: armed=%d %+v", sup.armed, ctl.Snapshot())
	}
}

func TestControllerThermalRequiredSensorRefuses(t *testing.T) {
	sup := &thermalSupervisor{}
	broker := &thermalBroker{}
	pol, err := ParsePolicy(policyConfig(map[string]string{KeyGuards: `{"thermal":{"cpu_max_c":85,"cpu_resume_c":70,"required":true}}`}))
	if err != nil {
		t.Fatal(err)
	}
	ctl, _ := NewController(ControllerConfig{
		Desired:      func() Desired { return Desired{Present: true, Policy: pol} },
		Broker:       broker,
		Supervisor:   sup,
		Provisioning: provisionedState,
	})
	ctl.Tick(context.Background())
	s := ctl.Snapshot()
	if s.State != StateRefused || len(s.PauseReasons) != 1 || s.PauseReasons[0].Reading != ThermalSensorUnavailable {
		t.Fatalf("missing required sensor: %+v", s)
	}
	if broker.mints != 0 || sup.armed != 0 {
		t.Fatal("armed a slot without the required sensor")
	}
}
