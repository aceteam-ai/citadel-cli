package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/compose"
	docbench "github.com/aceteam-ai/citadel-cli/internal/docparse/bench"
	"github.com/aceteam-ai/citadel-cli/internal/engine"
)

func fakeDocparseEngine(t *testing.T, model string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"data":[{"id":%q}]}`, model)
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"model": model,
			"choices": []map[string]any{{
				"message":       map[string]string{"content": "<doclang><title><loc_10><loc_10><loc_400><loc_40>FIELD TRIAL MEMO</title></doclang>"},
				"finish_reason": "stop",
			}},
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func benchDeps(t *testing.T, base string, stdout *bytes.Buffer) docparseBenchDeps {
	return docparseBenchDeps{
		Now:     func() time.Time { return time.Date(2026, 12, 7, 1, 2, 3, 0, time.UTC) },
		Version: "vTEST",
		Stdout:  stdout,
		GPU: func(context.Context) ([]docbench.GPUSample, error) {
			return []docbench.GPUSample{{Name: "Fake GPU", Driver: "1.0", UsedMiB: 100, TotalMiB: 1000}}, nil
		},
		Progress: func(string, ...any) {},
		NewTarget: func(o docparseBenchOptions, _ []docbench.Spec, _ func(string, ...any)) (docbench.Target, error) {
			return &docbench.URLTarget{BaseURL: base, ImageRef: o.ImageRef}, nil
		},
	}
}

func TestDocparseBenchRunWritesResults(t *testing.T) {
	srv := fakeDocparseEngine(t, engine.GraniteDoclingModel500M)
	out := filepath.Join(t.TempDir(), "res")
	var stdout bytes.Buffer
	opts := docparseBenchOptions{
		Sample: true, Engines: []string{"granite-docling:500m"}, BaseURL: srv.URL, Out: out,
		Warmup: 1, Repeat: 1, Timeout: 30 * time.Second, VRAMInterval: time.Millisecond, GPUIndex: -1,
	}
	if err := docparseBenchRun(context.Background(), opts, benchDeps(t, srv.URL, &stdout)); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "results.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("bad line %q: %v", line, err)
		}
		types = append(types, m["type"].(string))
		if m["type"] == "summary" {
			if m["citadel_version"] != "vTEST" || m["model"] != engine.GraniteDoclingModel500M {
				t.Errorf("summary provenance = %v", m)
			}
			if gpu, _ := m["gpu"].(map[string]any); gpu == nil || gpu["driver"] != "1.0" {
				t.Errorf("summary gpu = %v", m["gpu"])
			}
		}
	}
	// run, 1 warm-up, 4 pages, summary.
	if got := strings.Join(types, ","); got != "run,page,page,page,page,page,summary" {
		t.Errorf("records = %s", got)
	}
	md, err := os.ReadFile(filepath.Join(out, "summary.md"))
	if err != nil || !strings.Contains(string(md), "granite-docling") || !strings.Contains(string(md), "Fake GPU") {
		t.Errorf("summary.md = %q, %v", md, err)
	}
	if !strings.Contains(stdout.String(), "Wrote ") {
		t.Errorf("stdout = %q", stdout.String())
	}
	if _, err := os.Stat(filepath.Join(out, "sample-pages", "page-02-table.png")); err != nil {
		t.Errorf("sample pages not written beside the results: %v", err)
	}

	// A second run into the same directory must not overwrite the first.
	err = docparseBenchRun(context.Background(), opts, benchDeps(t, srv.URL, &stdout))
	if err == nil || !strings.Contains(err.Error(), "new --out directory") {
		t.Errorf("rerun into the same directory = %v", err)
	}
	after, _ := os.ReadFile(filepath.Join(out, "results.jsonl"))
	if !bytes.Equal(after, data) {
		t.Error("the first run's results were modified")
	}
}

func TestDocparseBenchRunFailsWhenNoEngineRuns(t *testing.T) {
	out := filepath.Join(t.TempDir(), "res")
	var stdout bytes.Buffer
	// Nothing listens here: the engine never answers /v1/models.
	opts := docparseBenchOptions{
		Sample: true, Engines: []string{"granite-docling"}, BaseURL: "http://127.0.0.1:1", Out: out,
		Repeat: 1, Timeout: time.Second, VRAMInterval: time.Millisecond, GPUIndex: -1,
	}
	err := docparseBenchRun(context.Background(), opts, benchDeps(t, "http://127.0.0.1:1", &stdout))
	if err == nil || !strings.Contains(err.Error(), "did not run") {
		t.Fatalf("err = %v", err)
	}
	// The failure is still reported, not lost.
	md, _ := os.ReadFile(filepath.Join(out, "summary.md"))
	if !strings.Contains(string(md), "Did not complete") {
		t.Errorf("summary.md = %s", md)
	}
}

func TestValidateDocparseBenchOptions(t *testing.T) {
	good := docparseBenchOptions{Sample: true, Repeat: 1, Timeout: time.Second, StartTimeout: time.Second, VRAMInterval: time.Second}
	cases := []struct {
		name string
		mut  func(*docparseBenchOptions)
		want string
	}{
		{"ok", func(*docparseBenchOptions) {}, ""},
		{"neither", func(o *docparseBenchOptions) { o.Sample = false }, "exactly one"},
		{"both", func(o *docparseBenchOptions) { o.Pages = "x" }, "exactly one"},
		{"repeat", func(o *docparseBenchOptions) { o.Repeat = 0 }, "--repeat"},
		{"base-url two engines", func(o *docparseBenchOptions) { o.BaseURL = "http://127.0.0.1:1"; o.Engines = []string{"a", "b"} }, "exactly one --engine"},
		{"base-url no engine", func(o *docparseBenchOptions) { o.BaseURL = "http://127.0.0.1:1" }, "exactly one --engine"},
		{"keep-running with base-url", func(o *docparseBenchOptions) {
			o.BaseURL, o.Engines, o.KeepRunning = "http://127.0.0.1:1", []string{"granite-docling"}, true
		}, "--keep-running"},
		{"image without base-url", func(o *docparseBenchOptions) { o.ImageRef = "x" }, "--image"},
	}
	for _, c := range cases {
		o := good
		c.mut(&o)
		err := validateDocparseBenchOptions(docparseBenchCmd, o)
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
}

func TestDocparseBenchCommandIsRegistered(t *testing.T) {
	c, _, err := rootCmd.Find([]string{"docparse", "bench"})
	if err != nil || c != docparseBenchCmd {
		t.Fatalf("docparse bench not found: %v", err)
	}
	for _, f := range []string{"pages", "sample", "engine", "base-url", "image", "out", "warmup", "repeat", "timeout", "max-tokens", "start-timeout", "vram-interval", "gpu-index", "keep-running"} {
		if c.Flags().Lookup(f) == nil {
			t.Errorf("missing flag --%s", f)
		}
	}
}

func TestComposeImageRef(t *testing.T) {
	yml := "services:\n  x:\n    image: docker.io/vllm/vllm-openai:nightly@sha256:" + strings.Repeat("a", 64) + "\n    container_name: c\n"
	if got := composeImageRef(yml); !strings.HasSuffix(got, "@sha256:"+strings.Repeat("a", 64)) {
		t.Errorf("ref = %q", got)
	}
	if composeImageRef("services: {}") != "" {
		t.Error("no image")
	}
}

func TestImageFactsNeverInfersADigest(t *testing.T) {
	d := "sha256:" + strings.Repeat("b", 64)
	// A floating tag and an inspect that finds the digest.
	run := func(args ...string) (string, error) {
		switch args[0] {
		case "inspect":
			return "sha256:imageid", nil
		case "image":
			return `["docker.io/vllm/vllm-openai@` + d + `"]`, nil
		}
		return "", errors.New("unexpected")
	}
	f := imageFactsFromRuntime("docker.io/vllm/vllm-openai:unlimited-ocr", "c", run)
	if f.Digest != d || f.DigestSource != docbench.DigestFromInspect || f.ImageID != "sha256:imageid" {
		t.Errorf("facts = %+v", f)
	}
	// Inspect unavailable: a floating tag has no digest, and says so.
	f = imageFactsFromRuntime("docker.io/vllm/vllm-openai:unlimited-ocr", "c", func(...string) (string, error) { return "", errors.New("no engine") })
	if f.Digest != "" || f.DigestSource != docbench.DigestUnknown {
		t.Errorf("floating tag with no inspect = %+v", f)
	}
	// Inspect unavailable but the compose file pins a digest: reported as a pin.
	pinned := "docker.io/vllm/vllm-openai:nightly@" + d
	f = imageFactsFromRuntime(pinned, "c", func(...string) (string, error) { return "", errors.New("no engine") })
	if f.Digest != d || f.DigestSource != docbench.DigestFromComposePin {
		t.Errorf("pinned = %+v", f)
	}
	// Digests of other repositories are not used.
	other := func(args ...string) (string, error) {
		if args[0] == "inspect" {
			return "id", nil
		}
		return `["example.com/other@` + d + `"]`, nil
	}
	if f := imageFactsFromRuntime("docker.io/vllm/vllm-openai:x", "c", other); f.Digest != "" {
		t.Errorf("a foreign repo digest must not be adopted: %+v", f)
	}
	if got := pickRepoDigest("", []string{"a@" + d, "b@" + d}); got != "" {
		t.Errorf("several candidates must not be guessed among, got %q", got)
	}
}

func writeBenchManifest(t *testing.T, dir string, services ...Service) {
	t.Helper()
	if err := writeManifest(filepath.Join(dir, "citadel.yaml"), &CitadelManifest{Services: services}); err != nil {
		t.Fatal(err)
	}
}

func benchDesired(t *testing.T, dir, name string) (present bool, desired string) {
	t.Helper()
	m, err := readManifestAt(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range m.Services {
		if s.Name == name {
			return true, s.DesiredStatus
		}
	}
	return false, ""
}

// TestBenchControllerRestoresModelSelection: a start persists the model into
// the engine's env file; the harness puts the prior selection back.
func TestBenchControllerRestoresModelSelection(t *testing.T) {
	dir := t.TempDir()
	envPath := compose.SiblingEnvPath(filepath.Join(dir, "services", "granite-docling.yml"))
	c := &docparseBenchController{configDir: dir, saved: map[string]savedEngineState{}, logf: func(string, ...any) {}}
	key := "GRANITE_DOCLING_MODEL"
	writeBenchManifest(t, dir, Service{Name: "granite-docling", ComposeFile: "services/granite-docling.yml"})

	// The node was set to 500M; a bench start switches it to 2B; restore returns 500M.
	if err := compose.UpsertEnvVar(envPath, key, engine.GraniteDoclingModel500M); err != nil {
		t.Fatal(err)
	}
	c.snapshotNodeState("granite-docling")
	compose.UpsertEnvVar(envPath, key, engine.GraniteDoclingModel2B)
	if err := c.Restore(""); err != nil {
		t.Fatal(err)
	}
	if v, _ := compose.ReadEnvVar(envPath, key); v != engine.GraniteDoclingModel500M {
		t.Errorf("restored = %q", v)
	}

	// No prior selection: restore leaves the registry default (what absent means).
	os.Remove(envPath)
	c.snapshotNodeState("granite-docling")
	compose.UpsertEnvVar(envPath, key, engine.GraniteDoclingModel500M)
	if err := c.Restore(""); err != nil {
		t.Fatal(err)
	}
	if v, _ := compose.ReadEnvVar(envPath, key); v != engine.GraniteDoclingModel2B {
		t.Errorf("restored default = %q", v)
	}

	// An engine without a model allowlist has no env selection to restore.
	c.snapshotNodeState("unlimited-ocr")
	if st := c.saved["unlimited-ocr"]; st.envKey != "" {
		t.Errorf("saved = %+v", st)
	}

	// The engine left running keeps what its start set.
	os.Remove(envPath)
	c.saved = map[string]savedEngineState{}
	c.snapshotNodeState("granite-docling")
	compose.UpsertEnvVar(envPath, key, engine.GraniteDoclingModel500M)
	if err := c.Restore("granite-docling"); err != nil {
		t.Fatal(err)
	}
	if v, _ := compose.ReadEnvVar(envPath, key); v != engine.GraniteDoclingModel500M {
		t.Errorf("a kept engine's selection must stay as started, got %q", v)
	}
}

// TestBenchControllerRestoresBootStopMarker: SERVICE_START adds a missing
// manifest entry and clears a stop marker; without restoring it the next boot
// would start engines the harness introduced.
func TestBenchControllerRestoresBootStopMarker(t *testing.T) {
	dir := t.TempDir()
	c := &docparseBenchController{configDir: dir, saved: map[string]savedEngineState{}, logf: func(string, ...any) {}}

	// Before: unlimited-ocr absent, granite-docling stopped, a third engine unmarked.
	writeBenchManifest(t, dir,
		Service{Name: "granite-docling", ComposeFile: "services/granite-docling.yml", DesiredStatus: "stopped"},
		Service{Name: "other", ComposeFile: "services/other.yml"})
	c.snapshotNodeState("unlimited-ocr")
	c.snapshotNodeState("granite-docling")
	c.snapshotNodeState("other")

	// After the starts: all present, no markers (what SERVICE_START leaves).
	writeBenchManifest(t, dir,
		Service{Name: "granite-docling", ComposeFile: "services/granite-docling.yml"},
		Service{Name: "other", ComposeFile: "services/other.yml"},
		Service{Name: "unlimited-ocr", ComposeFile: "services/unlimited-ocr.yml"})
	if err := c.Restore(""); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"unlimited-ocr": "stopped", "granite-docling": "stopped", "other": ""} {
		if present, got := benchDesired(t, dir, name); !present || got != want {
			t.Errorf("%s: present=%v desired=%q, want %q", name, present, got, want)
		}
	}

	// An engine whose start failed before it reached the manifest is not an error.
	c2 := &docparseBenchController{configDir: dir, saved: map[string]savedEngineState{}, logf: func(string, ...any) {}}
	c2.snapshotNodeState("never-added")
	if err := c2.Restore(""); err != nil {
		t.Errorf("an engine that never reached the manifest: %v", err)
	}
}
