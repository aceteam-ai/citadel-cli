// internal/jobs/service_handler_gguf_test.go
//
// SERVICE_START model selection for the GGUF engines (aceteam-ai/citadel-cli#2201):
// the job's model reference is resolved to a file under the engine's model
// store and the resolved file, not the reference, is what is persisted.
package jobs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/cacheindex"
	"github.com/aceteam-ai/citadel-cli/internal/compose"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	embeddedservices "github.com/aceteam-ai/citadel-cli/services"
)

// newGGUFTestHandler declares llamacpp and bonsai (type: docker), materializes
// their compose files and points both model stores at temp dirs.
func newGGUFTestHandler(t *testing.T) (h *ServiceHandler, cfg, llamaStore, bonsaiStore string) {
	t.Helper()
	cfg = t.TempDir()
	manifest := `node:
  name: test-node
services:
  - name: llamacpp
    type: docker
    compose_file: services/llamacpp.yml
  - name: bonsai
    type: docker
    compose_file: services/bonsai.yml
`
	if err := os.WriteFile(filepath.Join(cfg, "citadel.yaml"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cfg, "services"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"llamacpp", "bonsai"} {
		if err := os.WriteFile(filepath.Join(cfg, "services", name+".yml"), []byte(embeddedservices.ServiceMap[name]), 0600); err != nil {
			t.Fatal(err)
		}
	}
	llamaStore, bonsaiStore = t.TempDir(), t.TempDir()
	origLlama := llamaCppCacheDirFn
	llamaCppCacheDirFn = func() string { return llamaStore }
	t.Cleanup(func() { llamaCppCacheDirFn = origLlama })
	// bonsaiCacheDir derives from the home directory.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	bonsaiStore = filepath.Join(home, "citadel-cache", embeddedservices.BonsaiCacheDirName)
	if err := os.MkdirAll(bonsaiStore, 0755); err != nil {
		t.Fatal(err)
	}
	h = NewServiceHandler(cfg)
	return h, cfg, llamaStore, bonsaiStore
}

func writeStoreFiles(t *testing.T, dir string, rels ...string) {
	t.Helper()
	for _, r := range rels {
		p := filepath.Join(dir, filepath.FromSlash(r))
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("GGUF"), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestResolveServiceModelFile(t *testing.T) {
	_, _, llama, bonsai := newGGUFTestHandler(t)
	writeStoreFiles(t, llama,
		"Big-Q4_K_M/Big-Q4_K_M-00001-of-00002.gguf",
		"Big-Q4_K_M/Big-Q4_K_M-00002-of-00002.gguf",
		"Big-Q8_0.gguf")
	writeStoreFiles(t, bonsai, "Bonsai-27B-Q1_0.gguf")

	// A sharded set selected by quantization name resolves to shard 00001.
	got, err := resolveServiceModelFile("llamacpp", "Big:Q4_K_M")
	if err != nil || got != "Big-Q4_K_M/Big-Q4_K_M-00001-of-00002.gguf" {
		t.Errorf("sharded = %q, %v", got, err)
	}
	// Two quants of one repo are ambiguous until one is named.
	if _, err := resolveServiceModelFile("llamacpp", "Big"); !errors.Is(err, embeddedservices.ErrGGUFAmbiguous) {
		t.Errorf("want ambiguous: %v", err)
	}
	if got, err := resolveServiceModelFile("bonsai", "Bonsai-27B-Q1_0.gguf"); err != nil || got != "Bonsai-27B-Q1_0.gguf" {
		t.Errorf("bonsai = %q, %v", got, err)
	}
	// Engines that do not select a GGUF keep the reference untouched.
	if got, err := resolveServiceModelFile("vllm", "Qwen/Qwen3-8B"); err != nil || got != "Qwen/Qwen3-8B" {
		t.Errorf("vllm = %q, %v", got, err)
	}
	if _, err := resolveServiceModelFile("llamacpp", "../escape.gguf"); !errors.Is(err, embeddedservices.ErrGGUFOutsideStore) {
		t.Errorf("traversal: %v", err)
	}
}

// TestGGUFRepoIDResolvesThroughCacheIndex: a repo id resolves to the files its
// pull recorded in the cache index, since a --local-dir pull does not keep the
// repo id in the path.
func TestGGUFRepoIDResolvesThroughCacheIndex(t *testing.T) {
	_, _, llama, _ := newGGUFTestHandler(t)
	writeStoreFiles(t, llama, "a-Q4_K_M.gguf", "other-Q4_K_M.gguf")
	if f := ggufRepoFiles("llamacpp"); f != nil && f("org/a-GGUF") != nil {
		t.Fatalf("no cache index is open in tests, got a repo lookup result")
	}
	store := withTestCacheIndex(t)
	if err := store.Upsert(cacheindex.Entry{
		CacheDir: embeddedservices.LlamaCppCacheDirName,
		Family:   embeddedservices.CacheFamilyGGUFDir,
		Model:    "org/a-GGUF",
		Engine:   "llamacpp",
		Files:    []string{"a-Q4_K_M.gguf"},
	}); err != nil {
		t.Fatal(err)
	}
	got, err := resolveServiceModelFile("llamacpp", "org/a-GGUF")
	if err != nil || got != "a-Q4_K_M.gguf" {
		t.Errorf("repo id = %q, %v", got, err)
	}
}

// TestGGUFRepoIDHubLookupWinsOverPopulatedCacheIndex pins the hub-first rule in
// ggufRepoFiles (aceteam-ai/citadel-cli#2257): when the engine's configured
// store is a Hugging Face hub layout, a repo id must resolve through the hub
// snapshot even when the cache index has an entry for the same repo. Otherwise
// the index would hand ResolveGGUFModel a file that need not exist in the hub.
func TestGGUFRepoIDHubLookupWinsOverPopulatedCacheIndex(t *testing.T) {
	const (
		repo   = "org/repo-GGUF"
		commit = "0123456789abcdef0123456789abcdef01234567"
		file   = "from-hub.gguf"
	)
	hub := t.TempDir()
	writeStoreFiles(t, filepath.Join(hub, "models--org--repo-GGUF", "snapshots", commit), file)
	useModelStore(t, embeddedservices.ModelStoreConfig{
		Roots: map[string]string{"llamacpp": hub},
	}, nil, nil)

	// A populated index naming a different file must not take precedence.
	store := withTestCacheIndex(t)
	if err := store.Upsert(cacheindex.Entry{
		CacheDir: embeddedservices.LlamaCppCacheDirName,
		Family:   embeddedservices.CacheFamilyGGUFDir,
		Model:    repo,
		Engine:   "llamacpp",
		Files:    []string{"index-only.gguf"},
	}); err != nil {
		t.Fatal(err)
	}

	want := "models--org--repo-GGUF/snapshots/" + commit + "/" + file
	got, err := resolveServiceModelFile("llamacpp", repo)
	if err != nil || got != want {
		t.Fatalf("repo id resolved to (%q, %v), want the hub snapshot %q", got, err, want)
	}
}

// TestServiceStartGGUFModelPersistsAndSurvivesRestart drives SERVICE_START with
// PATH neutered, so the compose up fails after the persistence step.
func TestServiceStartGGUFModelPersistsAndSurvivesRestart(t *testing.T) {
	h, cfg, llama, _ := newGGUFTestHandler(t)
	t.Setenv("PATH", t.TempDir())
	h.gpuCount = func() int { return 1 }
	h.externalEngineServingFn = func(context.Context, string, int) ([]string, bool) { return nil, false }
	writeStoreFiles(t, llama,
		"M-Q4_K_M-00001-of-00002.gguf", "M-Q4_K_M-00002-of-00002.gguf", "M-Q8_0.gguf")
	envPath := filepath.Join(cfg, "services", "llamacpp.env")

	job := func(id string, payload map[string]string) []byte {
		out, err := h.Execute(JobContext{}, &nexus.Job{ID: id, Type: "SERVICE_START", Payload: payload})
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		return out
	}
	job("j1", map[string]string{"service": "llamacpp", "model": "M:Q4_K_M"})
	if v, ok := compose.ReadEnvVar(envPath, "LLAMACPP_MODEL"); !ok || v != "M-Q4_K_M-00001-of-00002.gguf" {
		t.Fatalf("persisted LLAMACPP_MODEL = %q, %v", v, ok)
	}
	// Restart without a model leaves the selection in place for compose.
	job("j2", map[string]string{"service": "llamacpp"})
	if v, _ := compose.ReadEnvVar(envPath, "LLAMACPP_MODEL"); v != "M-Q4_K_M-00001-of-00002.gguf" {
		t.Errorf("plain restart clobbered LLAMACPP_MODEL: %q", v)
	}
	if args := compose.EnvFileArgs(filepath.Join(cfg, "services", "llamacpp.yml")); len(args) != 2 {
		t.Errorf("EnvFileArgs = %v", args)
	}

	// An ambiguous or escaping model is refused and leaves the selection alone.
	for _, bad := range []string{"M", "../x.gguf", "/etc/passwd", "missing"} {
		_, err := h.Execute(JobContext{}, &nexus.Job{ID: "bad", Type: "SERVICE_START",
			Payload: map[string]string{"service": "llamacpp", "model": bad}})
		if err == nil || !strings.Contains(err.Error(), "cannot select model") {
			t.Errorf("model %q: err = %v, want a refusal", bad, err)
		}
	}
	if v, _ := compose.ReadEnvVar(envPath, "LLAMACPP_MODEL"); v != "M-Q4_K_M-00001-of-00002.gguf" {
		t.Errorf("a refused model changed the selection: %q", v)
	}

	// Naming a different quant changes the persisted file.
	job("j3", map[string]string{"service": "llamacpp", "model": "M-Q8_0.gguf"})
	if v, _ := compose.ReadEnvVar(envPath, "LLAMACPP_MODEL"); v != "M-Q8_0.gguf" {
		t.Errorf("LLAMACPP_MODEL after change = %q", v)
	}
}

// TestServiceModelEnvVarAgreesWithHotswap: the variable a job persists is one
// the hotswap resolver reads, and the value it reads back is the resolved file.
func TestServiceModelEnvVarAgreesWithHotswap(t *testing.T) {
	for _, name := range []string{"vllm", "llamacpp", "bonsai"} {
		found := false
		for _, v := range status.EngineModelEnvVars(name) {
			if v == serviceModelEnvVar[name] {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: serviceModelEnvVar %q is not among the hotswap env vars %v", name, serviceModelEnvVar[name], status.EngineModelEnvVars(name))
		}
	}
	for name := range serviceModelEnvVar {
		if embeddedservices.IsGGUFModelEngine(name) && !strings.Contains(embeddedservices.ServiceMap[name], "${"+serviceModelEnvVar[name]) {
			t.Errorf("%s compose does not interpolate %s", name, serviceModelEnvVar[name])
		}
	}
}

// TestServiceStartBonsaiCatalogRepoIDResolvesToDefaultFile: the platform's
// catalog deploy sends the bonsai repo id as the model. It must resolve to the
// default GGUF (what MODEL_CACHE_PULL fetches) with no cache index open, as on a
// control-center worker, and with one whose entry is keyed by the file name
// (how pullBonsai records it).
func TestServiceStartBonsaiCatalogRepoIDResolvesToDefaultFile(t *testing.T) {
	for _, withIndex := range []bool{false, true} {
		h, cfg, _, bonsai := newGGUFTestHandler(t)
		t.Setenv("PATH", t.TempDir())
		h.gpuCount = func() int { return 1 }
		h.externalEngineServingFn = func(context.Context, string, int) ([]string, bool) { return nil, false }
		writeStoreFiles(t, bonsai, bonsaiGGUFFile)
		if withIndex {
			store := withTestCacheIndex(t)
			if err := store.Upsert(cacheindex.Entry{
				CacheDir: embeddedservices.BonsaiCacheDirName,
				Family:   embeddedservices.CacheFamilyGGUFDir,
				Model:    bonsaiGGUFFile,
				Engine:   "bonsai",
				Files:    []string{bonsaiGGUFFile},
			}); err != nil {
				t.Fatal(err)
			}
		}
		_, err := h.Execute(JobContext{}, &nexus.Job{ID: "bonsai-deploy", Type: "SERVICE_START",
			Payload: map[string]string{"service": "bonsai", "model": bonsaiRepo}})
		if err != nil && strings.Contains(err.Error(), "cannot select model") {
			t.Fatalf("index=%v: catalog repo id refused: %v", withIndex, err)
		}
		envPath := filepath.Join(cfg, "services", "bonsai.env")
		if v, ok := compose.ReadEnvVar(envPath, "BONSAI_MODEL"); !ok || v != bonsaiGGUFFile {
			t.Errorf("index=%v: persisted BONSAI_MODEL = %q, %v", withIndex, v, ok)
		}
	}
}

// With the file absent the repo id is refused (nothing to load), not mapped.
func TestBonsaiRepoIDRefusedWhenFileMissing(t *testing.T) {
	newGGUFTestHandler(t)
	if _, err := resolveServiceModelFile("bonsai", bonsaiRepo); !errors.Is(err, embeddedservices.ErrGGUFNotFound) {
		t.Errorf("err = %v, want not found", err)
	}
	// The built-in mapping is bonsai-only.
	if f := ggufRepoFiles("llamacpp"); f != nil && f(bonsaiRepo) != nil {
		t.Errorf("llamacpp must not map the bonsai repo id")
	}
}
