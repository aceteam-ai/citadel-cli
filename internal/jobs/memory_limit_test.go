package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/status"
	"github.com/aceteam-ai/citadel-cli/services"
	"gopkg.in/yaml.v3"
)

const (
	memLimitVar      = "CITADEL_LLAMACPP_MEM_LIMIT"
	memLimitManifest = `node:
  name: existing-node
services:
  - name: llamacpp
    compose_file: ./services/llamacpp.yml
    memory_limit: 20g
  - name: vllm
    compose_file: ./services/vllm.yml
`
	memLimitWant = memLimitVar + "=21474836480"
)

func writeMemLimitManifest(t *testing.T, dir, content string) string {
	t.Helper()
	path := filepath.Join(dir, "citadel.yaml")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestUpdateManifest_PreservesMemoryLimit is the aceteam-ai/citadel-cli#2171
// field-drop guard: APPLY_DEVICE_CONFIG rewrites the whole citadel.yaml
// through ManifestService, and serviceStart reads it through manifestService.
func TestUpdateManifest_PreservesMemoryLimit(t *testing.T) {
	dir := t.TempDir()
	path := writeMemLimitManifest(t, dir, memLimitManifest)
	if err := NewConfigHandler(dir).updateManifest(dir, &DeviceConfig{DeviceName: "existing-node"}); err != nil {
		t.Fatalf("updateManifest: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got CitadelManifest
	if err := yaml.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Services[0].MemoryLimit != "20g" {
		t.Fatalf("memory_limit dropped by APPLY_DEVICE_CONFIG:\n%s", data)
	}
	var m struct {
		Services []manifestService `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	if m.Services[0].MemoryLimit != "20g" || m.Services[1].MemoryLimit != "" {
		t.Fatalf("manifestService memory_limit = %+v", m.Services)
	}
}

func TestComposeEnvForEngineStartMemoryLimit(t *testing.T) {
	t.Setenv(memLimitVar, "1")
	dir := t.TempDir()
	h := &ServiceHandler{ConfigDir: dir, WorkspaceDir: t.TempDir()}

	// No manifest: an explicit empty entry, never the ambient value.
	env, err := h.composeEnvForEngineStart("llamacpp", "", nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := findEnvEntry(env, memLimitVar); got != memLimitVar+"=" || countKey(env, memLimitVar) != 1 {
		t.Fatalf("unset memory_limit must pin one empty entry: %v", env)
	}
	// The extra-args entry stays the final one.
	if !strings.HasPrefix(env[len(env)-1], services.EnvLlamacppExtraArgs+"=") {
		t.Fatalf("extra-args entry is no longer last: %v", env)
	}

	writeMemLimitManifest(t, dir, memLimitManifest)
	env, err = h.composeEnvForEngineStart("llamacpp", "", nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := findEnvEntry(env, memLimitVar); got != memLimitWant {
		t.Fatalf("memory cap = %q, want %q", got, memLimitWant)
	}

	writeMemLimitManifest(t, dir, "services:\n  - name: llamacpp\n    memory_limit: 20\n")
	if _, err := h.composeEnvForEngineStart("llamacpp", "", nil, nil, nil, nil); err == nil {
		t.Fatal("a refused memory_limit must fail the strict start")
	}
}

// TestBestEffortComposeUpSitesCarryMemoryLimit pins the APPLY_DEVICE_CONFIG
// and llama.cpp model-swap compose-up sites: the cap is applied, and a refused
// value degrades to the explicit empty entry instead of failing.
func TestBestEffortComposeUpSitesCarryMemoryLimit(t *testing.T) {
	dir := t.TempDir()
	path := writeMemLimitManifest(t, dir, memLimitManifest)
	ambient := []string{"PATH=/bin", memLimitVar + "=1"}
	var logs []string
	logf := func(_, format string, _ ...any) { logs = append(logs, format) }

	for name, env := range map[string][]string{
		"device config": deviceConfigServiceManifestEnv(ambient, path, "llamacpp"),
		"model swap":    llamacppModelSwapManifestEnv(ambient, path, "job-1", logf),
	} {
		if got, _ := findEnvEntry(env, memLimitVar); got != memLimitWant || countKey(env, memLimitVar) != 1 {
			t.Errorf("%s env = %v, want one %q", name, env, memLimitWant)
		}
	}

	writeMemLimitManifest(t, dir, "services:\n  - name: llamacpp\n    memory_limit: lots\n")
	for name, env := range map[string][]string{
		"device config": deviceConfigServiceManifestEnv(ambient, path, "llamacpp"),
		"model swap":    llamacppModelSwapManifestEnv(ambient, path, "job-2", logf),
	} {
		if got, _ := findEnvEntry(env, memLimitVar); got != memLimitVar+"=" {
			t.Errorf("%s: refused value must pin an empty entry: %v", name, env)
		}
	}
	if len(logs) == 0 {
		t.Error("the model-swap site must log a refused memory_limit")
	}
}

func TestRequireComposeConsumesMemoryLimit(t *testing.T) {
	dir := t.TempDir()
	servicesDir := filepath.Join(dir, "services")
	if err := os.MkdirAll(servicesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(servicesDir, "llamacpp.yml")
	h := &ServiceHandler{ConfigDir: dir, gpuCount: func() int { return 1 }}
	current := services.ServiceMap["llamacpp"]

	if err := os.WriteFile(path, []byte(current), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.requireComposeConsumesMemoryLimit("llamacpp", path); err != nil {
		t.Fatalf("current template refused: %v", err)
	}

	// The template from the previous release (registered in KnownComposeHashes)
	// is upgraded in place, not refused.
	old := removeMemLimitLines(t, current)
	sum := sha256.Sum256([]byte(old))
	if !services.KnownComposeHashes["llamacpp"][hex.EncodeToString(sum[:])] {
		t.Fatal("the pre-#2171 llamacpp template is not a known hash; the refresh would refuse it")
	}
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.requireComposeConsumesMemoryLimit("llamacpp", path); err != nil {
		t.Fatalf("unedited stale template must be refreshed: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != current {
		t.Fatal("stale template was not upgraded in place")
	}

	edited := old + "# operator edit\n"
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.requireComposeConsumesMemoryLimit("llamacpp", path); err == nil || !strings.Contains(err.Error(), memLimitVar) {
		t.Fatalf("hand-edited file must be refused naming the variable: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != edited {
		t.Fatal("hand-edited file was modified")
	}
}

// removeMemLimitLines reconstructs the pre-#2171 template: the four comment
// lines plus the two keys inserted after container_name.
func removeMemLimitLines(t *testing.T, content string) string {
	t.Helper()
	lines := strings.SplitAfter(content, "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "    # Manifest memory_limit (citadel-cli#2171)") {
			return strings.Join(append(lines[:i:i], lines[i+6:]...), "")
		}
	}
	t.Fatal("memory_limit block not found in the template")
	return ""
}

// TestServiceStartRejectsRefusedMemoryLimitBeforeEngineSideEffects: a refused
// memory_limit fails serviceStart naming it, before any engine, status or
// runtime probe.
func TestServiceStartRejectsRefusedMemoryLimitBeforeEngineSideEffects(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	probeCalls := 0
	h := &ServiceHandler{
		ConfigDir: t.TempDir(),
		dockerServiceRunningFn: func(string) bool {
			probeCalls++
			return false
		},
		externalEngineServingFn: func(_ context.Context, _ string, _ int) ([]string, bool) {
			probeCalls++
			return nil, false
		},
		collectStatus: func() (*status.NodeStatus, error) {
			probeCalls++
			return nil, nil
		},
	}
	svc := manifestService{
		Name:        "llamacpp",
		Type:        "docker",
		ComposeFile: "./services/llamacpp.yml",
		MemoryLimit: "100k",
	}
	out, err := h.serviceStart(JobContext{LogFn: func(string, string) {}}, svc, "", 1, 1, trustRemoteCodeEnable)
	if err != nil {
		t.Fatalf("serviceStart changed its serviceResult error contract: %v", err)
	}
	var result serviceResult
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatalf("decode: %v (%s)", err, out)
	}
	if result.Running || !strings.Contains(result.Error, "memory_limit") {
		t.Fatalf("want a refusal naming memory_limit, got %+v", result)
	}
	if probeCalls != 0 {
		t.Fatalf("refused memory_limit reached engine/runtime probes: %d calls", probeCalls)
	}
}
