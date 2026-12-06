package cmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	svcports "github.com/aceteam-ai/citadel-cli/services"
	"gopkg.in/yaml.v3"
)

// useModelStoreConfig installs a fixture model-store configuration through the
// seam, so no test reads or writes a real node manifest.
func useModelStoreConfig(t *testing.T, cfg svcports.ModelStoreConfig) {
	t.Helper()
	orig := nodeModelStoreConfig
	t.Cleanup(func() { nodeModelStoreConfig = orig })
	nodeModelStoreConfig = func() svcports.ModelStoreConfig { return cfg }
}

func newCmdStore(t *testing.T) (dir, real string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "store")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	real, _ = filepath.EvalSymlinks(dir)
	return dir, real
}

func envEntry(env []string, key string) (string, int) {
	val, n := "", 0
	for _, e := range env {
		if k, v, _ := strings.Cut(e, "="); k == key {
			val, n = v, n+1
		}
	}
	return val, n
}

const cmdModelStoreManifest = `node:
  name: n
services:
  - name: llamacpp
    compose_file: ./services/llamacpp.yml
model_store:
  llamacpp: /srv/models/llamacpp
model_store_allow_foreign_owner: [llamacpp]
`

func TestCitadelManifestModelStoreRoundTrips(t *testing.T) {
	var m CitadelManifest
	if err := yaml.Unmarshal([]byte(cmdModelStoreManifest), &m); err != nil {
		t.Fatal(err)
	}
	out, err := yaml.Marshal(&m)
	if err != nil {
		t.Fatal(err)
	}
	var back CitadelManifest
	if err := yaml.Unmarshal(out, &back); err != nil {
		t.Fatal(err)
	}
	if back.ModelStore["llamacpp"] != "/srv/models/llamacpp" || len(back.ModelStoreAllowForeignOwner) != 1 {
		t.Fatalf("round trip lost model_store:\n%s", out)
	}
	cfg := modelStoreConfigOf(&back)
	if cfg.Roots["llamacpp"] != "/srv/models/llamacpp" || cfg.AllowForeignOwner[0] != "llamacpp" {
		t.Fatalf("modelStoreConfigOf = %+v", cfg)
	}
	unset, _ := yaml.Marshal(CitadelManifest{})
	if strings.Contains(string(unset), "model_store") {
		t.Fatalf("an unset model_store leaked into the manifest:\n%s", unset)
	}
	if got := modelStoreConfigOf(nil); got.Roots != nil {
		t.Fatalf("nil manifest = %+v", got)
	}
}

func TestComposeEnvForStrictServiceStartModelStore(t *testing.T) {
	t.Setenv("CITADEL_WORKSPACE", t.TempDir())
	dir, real := newCmdStore(t)

	// Unset: explicit empty entries replace ambient values, extra args stay last.
	useModelStoreConfig(t, svcports.ModelStoreConfig{})
	t.Setenv(svcports.EnvLlamacppModelStore, "/etc")
	env, err := composeEnvForStrictServiceStart("llamacpp", Service{Name: "llamacpp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if v, n := envEntry(env, svcports.EnvLlamacppModelStore); v != "" || n != 1 {
		t.Fatalf("unset: path = %q (x%d), want one empty entry", v, n)
	}
	if env[len(env)-1] != svcports.EnvLlamacppExtraArgs+"=" {
		t.Fatalf("extra args must remain the final entry, got %q", env[len(env)-1])
	}

	// Configured: the validated, resolved path.
	useModelStoreConfig(t, svcports.ModelStoreConfig{Roots: map[string]string{"llamacpp": dir}})
	env, err = composeEnvForStrictServiceStart("llamacpp", Service{Name: "llamacpp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if v, n := envEntry(env, svcports.EnvLlamacppModelStore); v != real || n != 1 {
		t.Fatalf("configured: path = %q (x%d), want %q", v, n, real)
	}
	if v, _ := envEntry(env, svcports.EnvLlamacppModelStoreMode); v != "" {
		t.Fatalf("owned store mode = %q", v)
	}
	// A different engine's start is untouched by llamacpp's store.
	env, err = composeEnvForStrictServiceStart("vllm", Service{Name: "vllm"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, n := envEntry(env, svcports.EnvBonsaiModelStore); n != 0 {
		t.Fatal("vllm start must not carry model-store entries")
	}

	// A refused store refuses the start.
	useModelStoreConfig(t, svcports.ModelStoreConfig{Roots: map[string]string{"llamacpp": "relative/path"}})
	if _, err := composeEnvForStrictServiceStart("llamacpp", Service{Name: "llamacpp"}, nil); !errors.Is(err, svcports.ErrModelStoreRefused) {
		t.Fatalf("err = %v, want the store refusal", err)
	}
}

func TestComposeEnvForServiceValuesModelStoreBestEffort(t *testing.T) {
	t.Setenv("CITADEL_WORKSPACE", t.TempDir())
	t.Setenv(svcports.EnvBonsaiModelStore, "/etc")
	useModelStoreConfig(t, svcports.ModelStoreConfig{Roots: map[string]string{"bonsai": "relative"}})
	env := composeEnvForServiceValues("bonsai", Service{Name: "bonsai"})
	if v, n := envEntry(env, svcports.EnvBonsaiModelStore); v != "" || n != 1 {
		t.Fatalf("a refused store must degrade to the default mount, got %q (x%d)", v, n)
	}
	dir, real := newCmdStore(t)
	useModelStoreConfig(t, svcports.ModelStoreConfig{Roots: map[string]string{"bonsai": dir}})
	env = composeEnvForServiceValues("bonsai", Service{Name: "bonsai"})
	if v, _ := envEntry(env, svcports.EnvBonsaiModelStore); v != real {
		t.Fatalf("path = %q, want %q", v, real)
	}
}

func TestRequireComposeConsumesModelStoreCmd(t *testing.T) {
	dir := t.TempDir()
	servicesDir := filepath.Join(dir, "services")
	if err := os.MkdirAll(servicesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(servicesDir, "bonsai.yml")
	if err := os.WriteFile(path, []byte(svcports.ServiceMap["bonsai"]), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := requireComposeConsumesModelStore("bonsai", path); err != nil {
		t.Fatalf("current template refused: %v", err)
	}
	old := strings.Replace(svcports.ServiceMap["bonsai"],
		`"${CITADEL_BONSAI_MODEL_STORE:-~/citadel-cache/bonsai}:/models${CITADEL_BONSAI_MODEL_STORE_MODE:+:ro}"`,
		"~/citadel-cache/bonsai:/models", 1)
	sum := sha256.Sum256([]byte(old))
	h := hex.EncodeToString(sum[:])
	svcports.KnownComposeHashes["bonsai"][h] = true
	t.Cleanup(func() { delete(svcports.KnownComposeHashes["bonsai"], h) })
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := requireComposeConsumesModelStore("bonsai", path); err != nil {
		t.Fatalf("an unedited stale template must be refreshed: %v", err)
	}
	edited := old + "# operator edit\n"
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := requireComposeConsumesModelStore("bonsai", path); err == nil || !strings.Contains(err.Error(), "model_store") {
		t.Fatalf("hand-edited file must be refused: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != edited {
		t.Fatal("hand-edited file was modified")
	}
}

func TestModelStoreLinesShowTheStorePerEngine(t *testing.T) {
	dir, real := newCmdStore(t)
	if err := os.Mkdir(filepath.Join(dir, "models--org--repo"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := &CitadelManifest{
		Services:   []Service{{Name: "llamacpp"}, {Name: "bonsai"}, {Name: "vllm"}},
		ModelStore: map[string]string{"llamacpp": dir},
	}
	lines := modelStoreLines(m)
	if len(lines) != 2 || lines[0].engine != "bonsai" || lines[1].engine != "llamacpp" {
		t.Fatalf("lines = %+v, want bonsai and llamacpp only (vllm does not honor model_store)", lines)
	}
	if !strings.HasSuffix(lines[0].text, "(default)") {
		t.Errorf("bonsai = %q, want the default store", lines[0].text)
	}
	if want := real + " (hf-hub, read-write)"; lines[1].text != want {
		t.Errorf("llamacpp = %q, want %q", lines[1].text, want)
	}
	var buf bytes.Buffer
	printModelStoreSection(&buf, lines)
	if out := buf.String(); !strings.Contains(out, "Model stores") || !strings.Contains(out, "llamacpp: "+real) {
		t.Errorf("section:\n%s", out)
	}

	bad := &CitadelManifest{Services: []Service{{Name: "llamacpp"}}, ModelStore: map[string]string{"llamacpp": "rel"}}
	if l := modelStoreLines(bad); len(l) != 1 || !strings.HasPrefix(l[0].text, "REFUSED") {
		t.Errorf("a refused store must be shown as refused: %+v", l)
	}
	var empty bytes.Buffer
	printModelStoreSection(&empty, nil)
	if empty.Len() != 0 || modelStoreLines(nil) != nil {
		t.Error("nothing to show must print nothing")
	}
}
