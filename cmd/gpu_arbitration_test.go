package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/compose"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	"gopkg.in/yaml.v3"
)

func TestManifestGPUBlockParsesAndSurvivesRewrite(t *testing.T) {
	src := `node:
  name: n
services:
  - name: engine
    compose_file: services/engine.yml
    gpu:
      vram_mb: 20000
      priority: 10
      preemptible: false
  - name: voice
    compose_file: services/voice.yml
    gpu: {}
    preempted_by: engine
    preempt_reason: preempted by engine (priority 10)
`
	var m CitadelManifest
	if err := yaml.Unmarshal([]byte(src), &m); err != nil {
		t.Fatal(err)
	}
	engine := findServiceByName(m.Services, "engine")
	if engine == nil || engine.GPU == nil || engine.GPU.VRAMMB != 20000 || engine.GPU.Priority != 10 || engine.GPU.IsPreemptible() {
		t.Fatalf("engine gpu block = %+v", engine)
	}
	voice := findServiceByName(m.Services, "voice")
	if voice == nil || voice.GPU == nil || voice.GPU.Priority != 0 || !voice.GPU.IsPreemptible() || voice.PreemptedBy != "engine" {
		t.Fatalf("voice = %+v", voice)
	}

	// A cmd-side rewrite (setServiceDesiredStatus round-trips the struct) must
	// keep the gpu block and the preemption markers.
	nodeDir := writeManifestWithServices(t, m.Services)
	if err := setServiceDesiredStatus(nodeDir, "engine", "stopped"); err != nil {
		t.Fatal(err)
	}
	back := readServicesFromManifest(t, nodeDir)
	engine, voice = findServiceByName(back, "engine"), findServiceByName(back, "voice")
	if engine.GPU == nil || engine.GPU.Priority != 10 || engine.GPU.IsPreemptible() {
		t.Fatalf("rewrite dropped engine gpu block: %+v", engine.GPU)
	}
	if voice.GPU == nil || voice.PreemptedBy != "engine" || voice.PreemptReason == "" {
		t.Fatalf("rewrite dropped voice gpu block or markers: %+v", voice)
	}
}

func TestServicePreemptionHeld(t *testing.T) {
	m := &CitadelManifest{Services: []Service{
		{Name: "engine"},
		{Name: "voice", PreemptedBy: "engine"},
		{Name: "image", PreemptedBy: "gone"},
		{Name: "ocr"},
	}}
	if by, held := servicePreemptionHeld(m, m.Services[1]); !held || by != "engine" {
		t.Fatalf("voice: held=%v by=%q, want held by engine", held, by)
	}
	if _, held := servicePreemptionHeld(m, m.Services[2]); held {
		t.Fatal("a marker naming a service no longer installed is stale")
	}
	if _, held := servicePreemptionHeld(m, m.Services[3]); held {
		t.Fatal("an untagged service is not held")
	}
	m.Services[0].DesiredStatus = "stopped"
	if _, held := servicePreemptionHeld(m, m.Services[1]); held {
		t.Fatal("a marker naming an operator-stopped preemptor is stale: its GPU is free")
	}
}

func TestCheckManagedServiceHealthReportsPreempted(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"engine", "voice"} {
		if err := os.WriteFile(filepath.Join(dir, name+".yml"), []byte("services: {}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	manifest := &CitadelManifest{Services: []Service{
		{Name: "engine", ComposeFile: "engine.yml"},
		{Name: "voice", ComposeFile: "voice.yml", PreemptedBy: "engine", PreemptReason: "preempted by engine (priority 10)"},
	}}
	checks := checkManagedServiceHealth(manifest, dir, func(_ string, name string) (compose.ServiceState, error) {
		if name == "engine" {
			return compose.ServiceState{State: compose.StateRunning, Running: true}, nil
		}
		return compose.ServiceState{State: compose.StateStopped}, nil
	})
	if len(checks) != 2 || !checks[1].OK || checks[1].State != "preempted" || !strings.Contains(checks[1].Detail, "engine") {
		t.Fatalf("voice check = %+v, want OK preempted naming engine", checks[1])
	}
	if !managedServicesHealthy(checks) {
		t.Fatal("a preempted service is an expected state, not an unhealthy one")
	}
}

func TestGPUArbitrationSummary(t *testing.T) {
	no := false
	cases := []struct {
		svc  Service
		want string
	}{
		{Service{Name: "plain"}, ""},
		{Service{Name: "engine", GPU: &status.GPURequirement{VRAMMB: 20000, Priority: 10, Preemptible: &no}}, "priority 10, not preemptible, reserves 20000 MB"},
		{Service{Name: "custom", GPU: &status.GPURequirement{}}, "priority 0, preemptible, VRAM requirement unknown (set gpu.vram_mb)"},
	}
	for _, c := range cases {
		if got := gpuArbitrationSummary(c.svc); got != c.want {
			t.Errorf("%s: %q, want %q", c.svc.Name, got, c.want)
		}
	}
	if got := gpuArbitrationSummary(Service{Name: "vllm", GPU: &status.GPURequirement{}}); !strings.Contains(got, "engine estimate") {
		t.Errorf("vllm without vram_mb should show the engine estimate: %q", got)
	}
}

func TestAdmitGPUForStartSkipsServicesWithoutGPUBlock(t *testing.T) {
	old := gpuArbitrationConfigDir
	defer func() { gpuArbitrationConfigDir = old }()
	called := false
	gpuArbitrationConfigDir = func() string { called = true; return "" }
	if gs, err := beginGPUStart("", "plain", Service{Name: "plain"}, false); err != nil || gs != nil || called {
		t.Fatalf("no gpu block must not even resolve the manifest: err=%v called=%v", err, called)
	}
}

func TestModuleStartOfHeldVictimDoesNothing(t *testing.T) {
	configDir := writeManifestWithServices(t, []Service{
		{Name: "engine", Type: "docker", ComposeFile: filepath.Join("services", "engine.yml")},
		{Name: "voice", Type: "docker", ComposeFile: filepath.Join("services", "voice.yml"), PreemptedBy: "engine", PreemptReason: "test"},
	})
	before, err := os.ReadFile(filepath.Join(configDir, "citadel.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	ops, calls := newControlTestOps(map[string]bool{})
	if err := ops.Start(context.Background(), "voice"); err != nil {
		t.Fatalf("reconcile start of a held victim: %v", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("held victim must not be started, calls %v", *calls)
	}
	after, err := os.ReadFile(filepath.Join(configDir, "citadel.yaml"))
	if err != nil || string(after) != string(before) {
		t.Fatalf("held victim start rewrote citadel.yaml: %v", err)
	}
}

func TestBeginGPUStartRereadsServiceFromConfigDir(t *testing.T) {
	// An earlier start in the same pass tagged voice; the caller still holds
	// the untagged snapshot. The engine is operator-stopped, so no runtime
	// probe runs and the marker is stale: admission must still see it.
	configDir := writeManifestWithServices(t, []Service{
		{Name: "engine", Type: "docker", ComposeFile: filepath.Join("services", "engine.yml"), DesiredStatus: "stopped"},
		{Name: "voice", Type: "docker", ComposeFile: filepath.Join("services", "voice.yml"), PreemptedBy: "engine", PreemptReason: "test"},
	})
	gs, err := beginGPUStart(configDir, "voice", Service{Name: "voice"}, true)
	if err != nil || gs == nil {
		t.Fatalf("a stale snapshot must not skip admission: gs=%v err=%v", gs, err)
	}
}

func TestRefreshManifestServiceReadsDisk(t *testing.T) {
	configDir := writeManifestWithServices(t, []Service{
		{Name: "voice", Type: "docker", ComposeFile: filepath.Join("services", "voice.yml"), PreemptedBy: "engine"},
	})
	stale := &CitadelManifest{Services: []Service{{Name: "voice"}}}
	m, svc := refreshManifestService(configDir, stale, stale.Services[0])
	if svc.PreemptedBy != "engine" || m == stale {
		t.Fatalf("want the on-disk entry, got %+v", svc)
	}
	if m2, svc2 := refreshManifestService(configDir, stale, Service{Name: "gone"}); m2 != stale || svc2.Name != "gone" {
		t.Fatal("a service missing on disk must keep the caller's snapshot")
	}
}
