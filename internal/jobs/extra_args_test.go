package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	"github.com/aceteam-ai/citadel-cli/services"
	"gopkg.in/yaml.v3"
)

const extraArgsManifest = `node:
  name: existing-node
services:
  - name: llamacpp
    compose_file: ./services/llamacpp.yml
    extra_args: ["--jinja", "-c", "65536", "-ot", "per_layer_token_embd=CPU", "--n-cpu-moe", "20"]
  - name: vllm
    compose_file: ./services/vllm.yml
`

var extraArgsWant = []string{"--jinja", "-c", "65536", "-ot", "per_layer_token_embd=CPU", "--n-cpu-moe", "20"}

// TestUpdateManifest_PreservesExtraArgs is the aceteam-ai/citadel-cli#2200
// field-drop regression guard, identical in shape to PreservesServiceBind: the
// per-service extra_args list must round-trip through APPLY_DEVICE_CONFIG,
// whose updateManifest rewrites the whole citadel.yaml through ManifestService.
func TestUpdateManifest_PreservesExtraArgs(t *testing.T) {
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "citadel.yaml")
	if err := os.WriteFile(manifestPath, []byte(extraArgsManifest), 0600); err != nil {
		t.Fatal(err)
	}
	h := NewConfigHandler(dir)
	if err := h.updateManifest(dir, &DeviceConfig{DeviceName: "existing-node"}); err != nil {
		t.Fatalf("updateManifest: %v", err)
	}
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var got CitadelManifest
	if err := yaml.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	var args []string
	for _, s := range got.Services {
		if s.Name == "llamacpp" {
			args = s.ExtraArgs
		}
	}
	if !slices.Equal(args, extraArgsWant) {
		t.Fatalf("extra_args did not survive the APPLY_DEVICE_CONFIG round-trip: %v\n%s", args, data)
	}
	if !strings.Contains(string(data), "extra_args:") {
		t.Fatalf("round-tripped manifest lost the extra_args key:\n%s", data)
	}

	// The serviceHandler struct reads the same file; it must see the same list.
	var m struct {
		Services []manifestService `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.Services[0].ExtraArgs, extraArgsWant) {
		t.Fatalf("manifestService dropped extra_args: %+v", m.Services[0])
	}
}

func TestManifestServiceExtraArgsFromFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "citadel.yaml")
	if err := os.WriteFile(path, []byte(extraArgsManifest), 0600); err != nil {
		t.Fatal(err)
	}
	if got := manifestServiceExtraArgsFromFile(path, "llamacpp"); !slices.Equal(got, extraArgsWant) {
		t.Errorf("llamacpp = %v", got)
	}
	if got := manifestServiceExtraArgsFromFile(path, "vllm"); got != nil {
		t.Errorf("vllm = %v", got)
	}
	if got := manifestServiceExtraArgsFromFile(filepath.Join(t.TempDir(), "none.yaml"), "llamacpp"); got != nil {
		t.Errorf("missing file = %v", got)
	}
}

func TestExtraArgsComposeEnvFromManifest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "citadel.yaml")
	if err := os.WriteFile(path, []byte(extraArgsManifest), 0600); err != nil {
		t.Fatal(err)
	}
	ambient := []string{services.EnvLlamacppExtraArgs + "=--host 0.0.0.0", "X=1"}
	env, err := extraArgsComposeEnvFromManifest(ambient, path, "llamacpp")
	if err != nil {
		t.Fatal(err)
	}
	if want := services.EnvLlamacppExtraArgs + "=" + strings.Join(extraArgsWant, " "); env[len(env)-1] != want || len(env) != 2 {
		t.Fatalf("env = %v, want last %q", env, want)
	}

	bad := "services:\n  - name: llamacpp\n    extra_args: [\"--api-key\", \"x\"]\n"
	if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
		t.Fatal(err)
	}
	env, err = extraArgsComposeEnvFromManifest(ambient, path, "llamacpp")
	if err == nil || !strings.Contains(err.Error(), "--api-key") || env[len(env)-1] != services.EnvLlamacppExtraArgs+"=" {
		t.Fatalf("refused list must error and pin an empty value: %v %v", env, err)
	}

	// Unreadable manifest: explicit empty for the honoring service, untouched otherwise.
	env, err = extraArgsComposeEnvFromManifest(ambient, filepath.Join(dir, "gone.yaml"), "llamacpp")
	if err != nil || env[len(env)-1] != services.EnvLlamacppExtraArgs+"=" {
		t.Fatalf("missing manifest: %v %v", env, err)
	}
	env, err = extraArgsComposeEnvFromManifest(ambient, path, "vllm")
	if err != nil || !slices.Equal(env, ambient) {
		t.Fatalf("vllm: %v %v", env, err)
	}
}

func TestComposeEnvForEngineStartExtraArgs(t *testing.T) {
	h := &ServiceHandler{ConfigDir: t.TempDir(), WorkspaceDir: t.TempDir()}
	env, err := h.composeEnvForEngineStart("llamacpp", "", nil, nil, nil, extraArgsWant)
	if err != nil {
		t.Fatal(err)
	}
	if want := services.EnvLlamacppExtraArgs + "=" + strings.Join(extraArgsWant, " "); env[len(env)-1] != want {
		t.Errorf("last entry = %q, want %q", env[len(env)-1], want)
	}
	env, err = h.composeEnvForEngineStart("bonsai", "", nil, nil, nil, nil)
	if err != nil || env[len(env)-1] != services.EnvBonsaiExtraArgs+"=" {
		t.Errorf("unset must pin an explicit empty value: %v %v", env[len(env)-1], err)
	}
	if _, err := h.composeEnvForEngineStart("llamacpp", "", nil, nil, nil, []string{"--port", "1"}); err == nil {
		t.Error("engine start must refuse --port")
	}
	if _, err := h.composeEnvForEngineStart("vllm", "", nil, nil, nil, []string{"--jinja"}); err == nil {
		t.Error("engine start must refuse extra_args on an unsupported service")
	}
}

func TestServiceStartPayloadExtraArgs(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no container engine can start
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "citadel.yaml")
	initial := "node:\n  name: fixture\nservices:\n  - name: llamacpp\n    type: docker\n    compose_file: services/llamacpp.yml\n    extra_args: [\"--jinja\"]\n  - name: bonsai\n    type: docker\n    compose_file: services/bonsai.yml\n  - name: llamampere\n    type: docker\n    compose_file: services/llamampere.yml\n"
	if err := os.WriteFile(manifestPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "services"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"llamacpp", "bonsai", "llamampere"} {
		if err := os.WriteFile(filepath.Join(dir, "services", name+".yml"),
			[]byte(services.ServiceMap[name]), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h := NewServiceHandler(dir)
	h.WorkspaceDir = dir
	h.gpuCount = func() int { return 0 }
	h.externalEngineServingFn = func(context.Context, string, int) ([]string, bool) { return nil, false }
	start := func(service, raw string) ([]byte, error) {
		return h.Execute(JobContext{}, &nexus.Job{Type: "SERVICE_START", Payload: map[string]string{
			"service": service, "extra_args": raw,
		}})
	}

	args := []string{"--mmproj", "/models/side.gguf", "-c", "4096"}
	if out, err := start("llamacpp", `["--mmproj","/models/side.gguf","-c","4096"]`); err != nil {
		t.Fatalf("accepted list refused: %v (%s)", err, out)
	}
	m, err := h.loadManifest()
	if err != nil {
		t.Fatal(err)
	}
	if _, changed, err := h.applyServiceStartExtraArgs(m.Services[1], map[string]string{"extra_args": `["-c","2048"]`}); err != nil || !changed {
		t.Fatalf("bonsai list refused: %v", err)
	}
	if _, changed, err := h.applyServiceStartExtraArgs(m.Services[2], map[string]string{"extra_args": `["--ple","/models/side.gguf"]`}); err != nil || !changed {
		t.Fatalf("llamampere list refused: %v", err)
	}
	m, err = h.loadManifest()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.Services[0].ExtraArgs, args) ||
		!slices.Equal(m.Services[1].ExtraArgs, []string{"-c", "2048"}) ||
		!slices.Equal(m.Services[2].ExtraArgs, []string{"--ple", "/models/side.gguf"}) {
		t.Fatalf("payload did not replace only the selected list: %+v", m.Services)
	}
	env, err := h.composeEnvForEngineStart("llamacpp", "", nil, nil, nil, m.Services[0].ExtraArgs)
	if err != nil || env[len(env)-1] != services.EnvLlamacppExtraArgs+"="+strings.Join(args, " ") {
		t.Fatalf("compose env does not render persisted list: %v %v", env, err)
	}

	before, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Execute(JobContext{}, &nexus.Job{Type: "SERVICE_START", Payload: map[string]string{
		"service": "llamacpp",
	}}); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(manifestPath)
	if err != nil || !slices.Equal(before, after) {
		t.Fatalf("absent extra_args changed manifest: %v", err)
	}

	probes := 0
	h.dockerServiceRunningFn = func(string) bool { probes++; return false }
	if _, err := start("llamacpp", `["--port","1"]`); err == nil || !strings.Contains(err.Error(), "--port") {
		t.Fatalf("refused flag did not fail the start: %v", err)
	}
	if probes != 0 {
		t.Fatalf("refused flag reached engine probe: %d", probes)
	}
	if got, err := os.ReadFile(manifestPath); err != nil || !slices.Equal(got, before) {
		t.Fatalf("refused flag changed manifest: %v", err)
	}
	if _, err := start("bonsai", `["--ple","/elsewhere/side.gguf"]`); err == nil {
		t.Fatal("path outside /models was accepted")
	}
	if _, err := start("llamacpp", `null`); err == nil {
		t.Fatal("non-list payload was accepted")
	}
	if _, _, err := h.applyServiceStartExtraArgs(manifestService{Name: "llamacpp", Type: "native"},
		map[string]string{"extra_args": `["-c","4096"]`}); err == nil {
		t.Fatal("native service accepted compose-only arguments")
	}
	if _, err := h.Execute(JobContext{}, &nexus.Job{Type: "SERVICE_START", Payload: map[string]string{
		"service": "llamacpp", "image": "example.invalid/image", "extra_args": `[]`,
	}}); err == nil {
		t.Fatal("inline service start silently accepted extra_args")
	}
	if _, err := start("llamacpp", `[]`); err != nil {
		t.Fatalf("clearing list refused: %v", err)
	}
	m, err = h.loadManifest()
	if err != nil || len(m.Services[0].ExtraArgs) != 0 {
		t.Fatalf("empty list did not clear persisted args: %v %v", m, err)
	}
}

func TestServiceStartRefusedExtraArgsDoesNotMaterialize(t *testing.T) {
	for _, tc := range []struct {
		name        string
		manifest    string
		composeFile bool
	}{
		{"existing service", "services:\n  - name: llamacpp\n    type: docker\n    compose_file: services/llamacpp.yml\n", true},
		{"missing embedded service", "services: []\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			manifestPath := filepath.Join(dir, "citadel.yaml")
			if err := os.WriteFile(manifestPath, []byte(tc.manifest), 0o600); err != nil {
				t.Fatal(err)
			}
			composePath := filepath.Join(dir, "services", "llamacpp.yml")
			originalCompose := []byte("existing compose fixture\n")
			if tc.composeFile {
				if err := os.Mkdir(filepath.Dir(composePath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(composePath, originalCompose, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			h := NewServiceHandler(dir)
			h.gpuCount = func() int { t.Fatal("refused start reached compose selection"); return 0 }
			_, err := h.Execute(JobContext{}, &nexus.Job{Type: "SERVICE_START", Payload: map[string]string{
				"service": "llamacpp", "extra_args": `["--port","1"]`,
			}})
			if err == nil || !strings.Contains(err.Error(), "--port") {
				t.Fatalf("refused flag did not fail start: %v", err)
			}
			gotManifest, err := os.ReadFile(manifestPath)
			if err != nil || string(gotManifest) != tc.manifest {
				t.Fatalf("refused start changed manifest: %v (%q)", err, gotManifest)
			}
			gotCompose, err := os.ReadFile(composePath)
			if tc.composeFile {
				if err != nil || !slices.Equal(gotCompose, originalCompose) {
					t.Fatalf("refused start changed compose file: %v (%q)", err, gotCompose)
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("refused start created compose file: %v (%q)", err, gotCompose)
			}
		})
	}
}

func TestRequireComposeConsumesExtraArgs(t *testing.T) {
	dir := t.TempDir()
	servicesDir := filepath.Join(dir, "services")
	if err := os.MkdirAll(servicesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(servicesDir, "llamacpp.yml")
	h := &ServiceHandler{ConfigDir: dir, gpuCount: func() int { return 1 }}

	// Current template: nothing to do.
	if err := os.WriteFile(path, []byte(services.ServiceMap["llamacpp"]), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.requireComposeConsumesExtraArgs("llamacpp", path); err != nil {
		t.Fatalf("current template refused: %v", err)
	}

	// A pre-#2200 template citadel itself wrote is upgraded in place, not refused.
	// Reconstruct it by dropping the new line from the current template and
	// registering that exact content as a known historical hash.
	old := strings.Replace(services.ServiceMap["llamacpp"], "      ${"+services.EnvLlamacppExtraArgs+":-}\n", "", 1)
	if old == services.ServiceMap["llamacpp"] {
		t.Fatal("test fixture did not remove the extra-args line")
	}
	sum := sha256.Sum256([]byte(old))
	oldHash := hex.EncodeToString(sum[:])
	services.KnownComposeHashes["llamacpp"][oldHash] = true
	t.Cleanup(func() { delete(services.KnownComposeHashes["llamacpp"], oldHash) })
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.requireComposeConsumesExtraArgs("llamacpp", path); err != nil {
		t.Fatalf("unedited stale template must be refreshed, got: %v", err)
	}
	got, _ := os.ReadFile(path)
	if !services.ComposeConsumesExtraArgs(string(got), "llamacpp") {
		t.Fatal("stale template was not upgraded in place")
	}

	// A hand-edited file (unknown hash) is refused and left byte-identical.
	edited := old + "# operator edit\n"
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	err := h.requireComposeConsumesExtraArgs("llamacpp", path)
	if err == nil || !strings.Contains(err.Error(), services.EnvLlamacppExtraArgs) {
		t.Fatalf("hand-edited file must be refused naming the variable: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != edited {
		t.Fatal("hand-edited file was modified")
	}
}

// TestServiceStartRejectsRefusedExtraArgsBeforeEngineSideEffects mirrors the
// #1209 policy guard: a refused flag fails serviceStart naming the flag, before
// any engine, status or runtime probe.
func TestServiceStartRejectsRefusedExtraArgsBeforeEngineSideEffects(t *testing.T) {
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
		ExtraArgs:   []string{"--host", "0.0.0.0"},
	}
	out, err := h.serviceStart(JobContext{LogFn: func(string, string) {}}, svc, "", 1, 1, trustRemoteCodeEnable)
	if err != nil {
		t.Fatalf("serviceStart changed its serviceResult error contract: %v", err)
	}
	var result serviceResult
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatalf("decode: %v (%s)", err, out)
	}
	if result.Running || !strings.Contains(result.Error, "--host") {
		t.Fatalf("want a refusal naming --host, got %+v", result)
	}
	if probeCalls != 0 {
		t.Fatalf("refused extra_args reached engine/runtime probes: %d calls", probeCalls)
	}
}

// findEnvEntry returns the env entry whose key is key, and whether it exists.
func findEnvEntry(env []string, key string) (string, bool) {
	for _, e := range env {
		if k, _, _ := strings.Cut(e, "="); k == key {
			return e, true
		}
	}
	return "", false
}

// TestDeviceConfigServiceManifestEnvCallSite pins the APPLY_DEVICE_CONFIG
// compose-up call site (aceteam-ai/citadel-cli#2218 item 9): the manifest's
// extra_args land as the CITADEL_LLAMACPP_EXTRA_ARGS entry, and a refused list
// degrades to the explicit empty entry instead of failing the start.
func TestDeviceConfigServiceManifestEnvCallSite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "citadel.yaml")
	if err := os.WriteFile(path, []byte(extraArgsManifest), 0600); err != nil {
		t.Fatal(err)
	}
	env := deviceConfigServiceManifestEnv([]string{"PATH=/bin"}, path, "llamacpp")
	want := services.EnvLlamacppExtraArgs + "=" + strings.Join(extraArgsWant, " ")
	if got, ok := findEnvEntry(env, services.EnvLlamacppExtraArgs); !ok || got != want {
		t.Fatalf("APPLY_DEVICE_CONFIG env = %v, want %q present", env, want)
	}
	if n := countKey(env, services.EnvLlamacppExtraArgs); n != 1 {
		t.Fatalf("%d copies of the extra-args entry: %v", n, env)
	}

	// A refused list degrades to the explicit empty entry (best-effort, logged).
	bad := "services:\n  - name: llamacpp\n    extra_args: [\"--api-key\", \"x\"]\n"
	if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
		t.Fatal(err)
	}
	env = deviceConfigServiceManifestEnv([]string{"PATH=/bin"}, path, "llamacpp")
	if got, ok := findEnvEntry(env, services.EnvLlamacppExtraArgs); !ok || got != services.EnvLlamacppExtraArgs+"=" {
		t.Fatalf("refused list must pin an explicit empty entry: %v (%q)", env, got)
	}

	// An unset manifest field also pins the explicit empty entry, never the
	// ambient value.
	unset := "services:\n  - name: llamacpp\n"
	if err := os.WriteFile(path, []byte(unset), 0600); err != nil {
		t.Fatal(err)
	}
	env = deviceConfigServiceManifestEnv([]string{services.EnvLlamacppExtraArgs + "=--host 0.0.0.0"}, path, "llamacpp")
	if got, ok := findEnvEntry(env, services.EnvLlamacppExtraArgs); !ok || got != services.EnvLlamacppExtraArgs+"=" {
		t.Fatalf("unset extra_args must pin an explicit empty entry: %v (%q)", env, got)
	}
}

func countKey(env []string, key string) int {
	n := 0
	for _, e := range env {
		if k, _, _ := strings.Cut(e, "="); k == key {
			n++
		}
	}
	return n
}

// TestLlamaCppModelSwapManifestEnvCallSite pins the legacy model-swap
// force-recreate call site (aceteam-ai/citadel-cli#2218 item 9): the manifest's
// extra_args land as the CITADEL_LLAMACPP_EXTRA_ARGS entry, and a refused list
// is logged and degraded to the explicit empty entry instead of failing the
// swap.
func TestLlamaCppModelSwapManifestEnvCallSite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "citadel.yaml")
	if err := os.WriteFile(path, []byte(extraArgsManifest), 0600); err != nil {
		t.Fatal(err)
	}
	var logs []string
	logf := func(level, format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}
	env := llamacppModelSwapManifestEnv([]string{"PATH=/bin"}, path, "job-1", logf)
	want := services.EnvLlamacppExtraArgs + "=" + strings.Join(extraArgsWant, " ")
	if got, ok := findEnvEntry(env, services.EnvLlamacppExtraArgs); !ok || got != want {
		t.Fatalf("model-swap env = %v, want %q present", env, want)
	}
	if len(logs) != 0 {
		t.Fatalf("a valid list must not log: %v", logs)
	}

	bad := "services:\n  - name: llamacpp\n    extra_args: [\"--api-key\", \"x\"]\n"
	if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
		t.Fatal(err)
	}
	logs = nil
	env = llamacppModelSwapManifestEnv([]string{services.EnvLlamacppExtraArgs + "=--host 0.0.0.0"}, path, "job-2", logf)
	if got, ok := findEnvEntry(env, services.EnvLlamacppExtraArgs); !ok || got != services.EnvLlamacppExtraArgs+"=" {
		t.Fatalf("refused list must pin an explicit empty entry: %v (%q)", env, got)
	}
	found := false
	for _, l := range logs {
		if strings.Contains(l, "extra_args ignored") && strings.Contains(l, "job-2") && strings.Contains(l, "--api-key") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the refusal must be logged naming the job and flag: %v", logs)
	}
}
