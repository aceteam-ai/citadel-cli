package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/compose"
	"github.com/aceteam-ai/citadel-cli/internal/engine"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	"github.com/aceteam-ai/citadel-cli/services"
)

// graniteDoclingPullFixture installs a fake `hf` that records its argv and
// writes a small weights file into the HF hub cache layout, so the real
// Execute -> pullHuggingFace path runs with no network and no real CLI.
func graniteDoclingPullFixture(t *testing.T) (hfHome, argvLog string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake-executable PATH resolution is unix-specific")
	}
	bin := t.TempDir()
	hfHome = t.TempDir()
	argvLog = filepath.Join(t.TempDir(), "argv.log")
	script := `echo "$@" >> "` + argvLog + `"
repo="$2"
dir="$HF_HOME/hub/models--$(echo "$repo" | sed 's#/#--#g')/snapshots/abc123"
mkdir -p "$dir" && echo weights > "$dir/model.safetensors"
`
	if err := os.WriteFile(filepath.Join(bin, "hf"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("HF_HOME", hfHome)
	t.Setenv("HF_HUB_CACHE", "")
	t.Setenv("HUGGINGFACE_HUB_CACHE", "")
	t.Setenv("XDG_CACHE_HOME", "")

	origTree := hfRepoTreeFn
	hfRepoTreeFn = func(context.Context, string) ([]hfTreeEntry, error) {
		return nil, errors.New("network access disabled in test")
	}
	t.Cleanup(func() { hfRepoTreeFn = origTree })
	withTestCacheIndex(t)
	return hfHome, argvLog
}

// MODEL_CACHE_PULL for granite-docling takes the HF hub-cache path for either
// model size (citadel-cli#2298), and records the engine on the result.
func TestModelCachePull_GraniteDoclingUsesHFHubPathForBothSizes(t *testing.T) {
	for _, model := range []string{engine.GraniteDoclingModel2B, engine.GraniteDoclingModel500M} {
		t.Run(model, func(t *testing.T) {
			hfHome, argvLog := graniteDoclingPullFixture(t)
			h := &ModelCachePullHandler{}
			out, err := h.Execute(JobContext{}, makeJob(map[string]string{
				"model_name": model,
				"engine":     "granite-docling",
			}))
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			var res modelCachePullResult
			if err := json.Unmarshal(out, &res); err != nil {
				t.Fatal(err)
			}
			if res.Status != "cached" || res.ModelName != model || res.Engine != "granite-docling" || res.SizeBytes == 0 {
				t.Fatalf("result = %+v", res)
			}
			argv, err := os.ReadFile(argvLog)
			if err != nil {
				t.Fatalf("fake hf was never run: %v", err)
			}
			if !strings.Contains(string(argv), "download "+model) {
				t.Errorf("hf argv = %q, want a download of %s", argv, model)
			}
			// The weights land where the compose mount looks (hub layout).
			entry := "models--" + strings.ReplaceAll(model, "/", "--")
			if _, err := os.Stat(filepath.Join(hfHome, "hub", entry)); err != nil {
				t.Errorf("hub-cache entry %s missing: %v", entry, err)
			}
		})
	}
}

// granite-docling is NOT self-provisioning: its compose does not pin weights
// into the cache for the pull to skip.
func TestModelCachePull_GraniteDoclingIsNotSelfProvisioning(t *testing.T) {
	if IsSelfProvisioningEngine("granite-docling") {
		t.Fatal("granite-docling must pull through the HF hub path, not be a no-op")
	}
	if c := services.EngineCacheDirs["granite-docling"]; c.Family != services.CacheFamilyHFHub {
		t.Fatalf("cache family = %v, want HF hub", c.Family)
	}
}

// The model id is validated as a plain HF repo id before any download starts.
func TestModelCachePull_GraniteDoclingRefusesUnsafeModelID(t *testing.T) {
	graniteDoclingPullFixture(t)
	h := &ModelCachePullHandler{}
	for _, bad := range []string{"../escape", "org/name; rm -rf /", "-flag"} {
		if _, err := h.Execute(JobContext{}, makeJob(map[string]string{
			"model_name": bad,
			"engine":     "granite-docling",
		})); err == nil {
			t.Errorf("model %q accepted, want refusal", bad)
		}
	}
}

// SERVICE_START with a model payload is how the 500M size is selected on a
// node: granite-docling persists GRANITE_DOCLING_MODEL, the variable the
// compose interpolates and the hotswap resolver reads.
func TestServiceStartModelSelectionForGraniteDocling(t *testing.T) {
	if got := serviceModelEnvVar["granite-docling"]; got != "GRANITE_DOCLING_MODEL" {
		t.Fatalf("serviceModelEnvVar = %q", got)
	}
	found := false
	for _, v := range status.EngineModelEnvVars("granite-docling") {
		found = found || v == "GRANITE_DOCLING_MODEL"
	}
	if !found {
		t.Errorf("hotswap env vars %v do not include GRANITE_DOCLING_MODEL", status.EngineModelEnvVars("granite-docling"))
	}
	if !strings.Contains(services.ServiceMap["granite-docling"], "${GRANITE_DOCLING_MODEL") {
		t.Error("compose does not interpolate GRANITE_DOCLING_MODEL")
	}

	h, dir := newModelTestHandler(t)
	if err := os.WriteFile(filepath.Join(dir, "services", "granite-docling.yml"),
		[]byte(services.ServiceMap["granite-docling"]), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := manifestService{Name: "granite-docling", Type: "docker", ComposeFile: "services/granite-docling.yml"}
	envPath := filepath.Join(dir, "services", "granite-docling.env")
	for _, model := range []string{engine.GraniteDoclingModel500M, engine.GraniteDoclingModel2B} {
		envVar, changed, err := h.persistServiceModel(JobContext{}, svc, model)
		if err != nil || envVar != "GRANITE_DOCLING_MODEL" || !changed {
			t.Fatalf("persist %s = (%q, %v, %v)", model, envVar, changed, err)
		}
		if v, ok := compose.ReadEnvVar(envPath, "GRANITE_DOCLING_MODEL"); !ok || v != model {
			t.Errorf("persisted = %q %v, want %s", v, ok, model)
		}
	}
}

// A well-formed repo id that is not one of the two sizes is refused before any
// download starts, on the pull path and on the SERVICE_START persist path.
func TestGraniteDoclingModelAllowlistPullAndPersist(t *testing.T) {
	for _, bad := range []string{"someone/else-model", "ibm-granite/granite-docling-v2-2b-extra", "ibm-granite/granite-docling-v2-8b", "ibm-granite/granite-docling"} {
		t.Run("pull/"+bad, func(t *testing.T) {
			_, argvLog := graniteDoclingPullFixture(t)
			_, err := (&ModelCachePullHandler{}).Execute(JobContext{}, makeJob(map[string]string{
				"model_name": bad,
				"engine":     "granite-docling",
			}))
			if !errors.Is(err, ErrModelNotAllowed) {
				t.Fatalf("err = %v, want ErrModelNotAllowed", err)
			}
			if _, statErr := os.Stat(argvLog); statErr == nil {
				t.Error("the downloader ran for a refused model")
			}
		})
		t.Run("persist/"+bad, func(t *testing.T) {
			h, dir := newModelTestHandler(t)
			if err := os.WriteFile(filepath.Join(dir, "services", "granite-docling.yml"),
				[]byte(services.ServiceMap["granite-docling"]), 0o600); err != nil {
				t.Fatal(err)
			}
			svc := manifestService{Name: "granite-docling", Type: "docker", ComposeFile: "services/granite-docling.yml"}
			if _, _, err := h.persistServiceModel(JobContext{}, svc, bad); !errors.Is(err, ErrModelNotAllowed) {
				t.Fatalf("err = %v, want ErrModelNotAllowed", err)
			}
			if _, present := compose.ReadEnvVar(filepath.Join(dir, "services", "granite-docling.env"), "GRANITE_DOCLING_MODEL"); present {
				t.Error("a refused model was persisted")
			}
		})
	}
	// vllm keeps taking any valid repo id.
	h, dir := newModelTestHandler(t)
	svc := manifestService{Name: "vllm", Type: "docker", ComposeFile: "services/vllm.yml"}
	if _, changed, err := h.persistServiceModel(JobContext{}, svc, "someone/else-model"); err != nil || !changed {
		t.Errorf("vllm persist = (%v, %v)", changed, err)
	}
	_ = dir
}
