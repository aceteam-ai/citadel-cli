package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/status"
)

func TestUsageLabel(t *testing.T) {
	if got := usageLabel(status.ServiceStatusStopped, nil); got != "-" {
		t.Errorf("stopped usage = %q, want -", got)
	}
	if got := usageLabel(status.ServiceStatusRunning, nil); got != "unknown" {
		t.Errorf("running no-signal usage = %q, want unknown", got)
	}
	if got := usageLabel(status.ServiceStatusRunning, &status.IdleState{Idle: false}); got != "busy" {
		t.Errorf("running busy usage = %q, want busy", got)
	}
	if got := usageLabel(status.ServiceStatusRunning, &status.IdleState{Idle: true, IdleSeconds: 120}); got != "idle 2m" {
		t.Errorf("running idle usage = %q, want idle 2m", got)
	}
}

func TestFootprintLabel(t *testing.T) {
	if got := footprintLabel(nil); got != "-" {
		t.Errorf("nil footprint = %q, want -", got)
	}
	fp := &status.ServiceFootprint{RAMBytes: 6 * 1 << 30, HasGPU: false}
	if got := footprintLabel(fp); got == "-" || got == "" {
		t.Errorf("footprint should render, got %q", got)
	}
}

func TestCollectServiceRowsAnnotatesCandidatesAndSorts(t *testing.T) {
	heavyIdle := &status.IdleState{Idle: true, IdleSeconds: 3600}
	st := &status.NodeStatus{
		Services: []status.ServiceInfo{
			{Name: "vllm", Status: status.ServiceStatusRunning, IdleState: heavyIdle,
				Footprint: &status.ServiceFootprint{VRAMBytes: 21 * 1 << 30, HasGPU: true}},
		},
		Apps: []status.AppInfo{
			{Name: "diffusers", Status: status.ServiceStatusRunning,
				IdleState: &status.IdleState{Idle: false}},
		},
	}
	candidates := map[string]bool{"service/vllm": true}
	rows := collectServiceRows(st, candidates)
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}
	// Sorted: apps ("app") before services ("service").
	if rows[0].name != "diffusers" || rows[1].name != "vllm" {
		t.Errorf("unexpected order: %s, %s", rows[0].name, rows[1].name)
	}
	if rows[1].note == "" {
		t.Errorf("vllm should be flagged (heavy+idle and candidate), note empty")
	}
	if rows[0].usage != "busy" {
		t.Errorf("diffusers usage = %q, want busy", rows[0].usage)
	}
}

func TestEnabledLabel(t *testing.T) {
	if enabledLabel(true) != "ENABLED" {
		t.Error("enabled true label wrong")
	}
	if enabledLabel(false) != "OFF (default)" {
		t.Error("enabled false label wrong")
	}
}

func TestAnnotateModelFilesAndServedModelFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "services"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "services", "llamacpp.env"),
		[]byte("LLAMACPP_MODEL=Big/Big-00001-of-00002.gguf\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := &CitadelManifest{Services: []Service{
		{Name: "llamacpp", ComposeFile: "services/llamacpp.yml"},
		{Name: "bonsai", ComposeFile: "services/bonsai.yml"},
		{Name: "vllm", ComposeFile: "services/vllm.yml"},
	}}
	files := servedModelFilesByService(manifest, dir)
	if files["llamacpp"] != "Big/Big-00001-of-00002.gguf" {
		t.Errorf("llamacpp = %q", files["llamacpp"])
	}
	if !strings.Contains(files["bonsai"], "(default)") {
		t.Errorf("bonsai with no env should show its default, got %q", files["bonsai"])
	}
	if _, ok := files["vllm"]; ok {
		t.Errorf("vllm must not get a GGUF model file")
	}

	rows := []serviceRow{
		{name: "llamacpp", kind: string(status.EntityService), note: "extra_args: -ngl 99"},
		{name: "vllm", kind: string(status.EntityService)},
	}
	annotateModelFiles(rows, files)
	if rows[0].note != "model: Big/Big-00001-of-00002.gguf, extra_args: -ngl 99" {
		t.Errorf("note = %q", rows[0].note)
	}
	if rows[1].note != "" {
		t.Errorf("vllm note = %q", rows[1].note)
	}
}
