package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/localmodels"
)

// connectFixture publishes a running host's state in a private temp dir and
// returns the state dir, the key and an env whose opencode config dir is a
// temp dir, so no real app config or local state is read.
func connectFixture(t *testing.T) (stateDir, key string, env harnessEnv) {
	t.Helper()
	stateDir = filepath.Join(t.TempDir(), "models")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	key, keyPath, err := localmodels.EnsureHostKey(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	state := localmodels.HostState{Version: 1, PID: os.Getpid(), Port: 41234, Model: "qwen-test", KeyFile: keyPath}
	if err := localmodels.WriteHostState(stateDir, state); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	env = harnessEnv{goos: "linux", home: home, opencodeDir: filepath.Join(home, "oc")}
	return stateDir, key, env
}

func readProvider(t *testing.T, path string) (map[string]any, map[string]any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("written config is not JSON: %v\n%s", err, data)
	}
	providers, _ := doc["provider"].(map[string]any)
	entry, _ := providers[localModelProviderName].(map[string]any)
	return doc, entry
}

func TestLocalModelsConnectPrintsWithoutWriting(t *testing.T) {
	stateDir, key, env := connectFixture(t)
	var out bytes.Buffer
	if err := testRunLocalModelsConnect("opencode", stateDir, env, false, false, false, strings.NewReader(""), &out, time.Now()); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	fileReference, err := json.Marshal("{file:" + filepath.Join(stateDir, localmodels.HostKeyFileName) + "}")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"baseURL": "http://127.0.0.1:41234/v1"`, `"@ai-sdk/openai-compatible"`, `"qwen-test"`, string(fileReference)} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, key) {
		t.Fatal("output contains the endpoint key itself")
	}
	if _, err := os.Stat(filepath.Join(env.opencodeDir, "opencode.json")); !os.IsNotExist(err) {
		t.Fatalf("print-only run created the config: %v", err)
	}
}

func TestLocalModelsConnectWriteKeepsOtherSettings(t *testing.T) {
	stateDir, key, env := connectFixture(t)
	if err := os.MkdirAll(env.opencodeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(env.opencodeDir, "opencode.json")
	old := `{"theme": "dark", "mcp": {"servers": {"citadel": {"type": "local", "command": ["citadel", "local", "mcp"]}}}, "provider": {"other": {"name": "Other"}}}` + "\n"
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	var out bytes.Buffer
	if err := testRunLocalModelsConnect("opencode", stateDir, env, true, true, false, strings.NewReader(""), &out, now); err != nil {
		t.Fatal(err)
	}
	doc, entry := readProvider(t, path)
	if doc["theme"] != "dark" || doc["mcp"] == nil || doc["provider"].(map[string]any)["other"] == nil {
		t.Fatalf("other settings were not kept: %v", doc)
	}
	opts, _ := entry["options"].(map[string]any)
	if opts["baseURL"] != "http://127.0.0.1:41234/v1" || opts["apiKey"] != "{file:"+filepath.Join(stateDir, localmodels.HostKeyFileName)+"}" {
		t.Fatalf("provider options = %v", opts)
	}
	models, _ := entry["models"].(map[string]any)
	if _, ok := models["qwen-test"]; !ok {
		t.Fatalf("provider models = %v", models)
	}
	data, _ := os.ReadFile(path)
	if strings.Contains(string(data), key) {
		t.Fatal("config file contains the endpoint key itself")
	}
	if b, err := os.ReadFile(path + ".bak-20261224T100000Z"); err != nil || string(b) != old {
		t.Fatalf("backup missing or changed: %v", err)
	}

	out.Reset()
	if err := testRunLocalModelsConnect("opencode", stateDir, env, true, true, false, strings.NewReader(""), &out, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "already has this entry") {
		t.Fatalf("re-run was not a no-op:\n%s", out.String())
	}
}

func TestLocalModelsConnectReplaceNeedsReplaceFlag(t *testing.T) {
	stateDir, _, env := connectFixture(t)
	if err := os.MkdirAll(env.opencodeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(env.opencodeDir, "opencode.json")
	old := `{"provider": {"` + localModelProviderName + `": {"name": "mine"}}}` + "\n"
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := testRunLocalModelsConnect("opencode", stateDir, env, true, true, false, strings.NewReader(""), &out, time.Now())
	if err == nil || !strings.Contains(err.Error(), "--replace") {
		t.Fatalf("--yes overwrote a different entry or gave no --replace hint: %v", err)
	}
	if b, _ := os.ReadFile(path); string(b) != old {
		t.Fatal("file changed without --replace")
	}
	if err := testRunLocalModelsConnect("opencode", stateDir, env, true, true, true, strings.NewReader(""), &out, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, entry := readProvider(t, path); entry["npm"] != "@ai-sdk/openai-compatible" {
		t.Fatalf("--replace did not write the entry: %v", entry)
	}
}

func TestLocalModelsConnectAsksBeforeWriting(t *testing.T) {
	stateDir, _, env := connectFixture(t)
	var out bytes.Buffer
	if err := testRunLocalModelsConnect("opencode", stateDir, env, true, false, false, strings.NewReader("n\n"), &out, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Nothing written.") {
		t.Fatalf("declined write reported:\n%s", out.String())
	}
	if _, err := os.Stat(filepath.Join(env.opencodeDir, "opencode.json")); !os.IsNotExist(err) {
		t.Fatalf("declined write created the config: %v", err)
	}
}

func TestLocalModelsConnectRefusals(t *testing.T) {
	_, _, env := connectFixture(t)
	empty := filepath.Join(t.TempDir(), "models")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := testRunLocalModelsConnect("opencode", empty, env, false, false, false, nil, &out, time.Now()); err == nil || !strings.Contains(err.Error(), "no local model is running") {
		t.Fatalf("missing host state: %v", err)
	}
	if err := testRunLocalModelsConnect("codex", empty, env, false, false, false, nil, &out, time.Now()); err == nil || !strings.Contains(err.Error(), "citadel local config codex") {
		t.Fatalf("app without a provider setting: %v", err)
	}
	if err := testRunLocalModelsConnect("nope", empty, env, false, false, false, nil, &out, time.Now()); err == nil || !strings.Contains(err.Error(), "unknown app") {
		t.Fatalf("unknown app: %v", err)
	}
}

func TestOpencodeProviderSpecRefusesUnsafeKeyPath(t *testing.T) {
	for _, keyFile := range []string{"relative/host-key", "/tmp/a}b/host-key"} {
		state := localmodels.HostState{Version: 1, PID: 1, Port: 1, Model: "m", KeyFile: keyFile}
		if _, err := opencodeProviderSpec(harnessEnv{goos: "linux", home: "/h"}, state); err == nil {
			t.Errorf("key file %q was accepted", keyFile)
		}
	}
}

func TestLocalModelsConnectRejectsUnexpectedKeyFile(t *testing.T) {
	stateDir, _, env := connectFixture(t)
	state, err := localmodels.ReadHostState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	state.KeyFile = filepath.Join(stateDir, "different-key")
	if err := localmodels.WriteHostState(stateDir, state); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := testRunLocalModelsConnect("opencode", stateDir, env, false, false, false, nil, &out, time.Now()); err == nil || !strings.Contains(err.Error(), "unexpected key file") {
		t.Fatalf("unexpected key file: %v", err)
	}
}

func TestLocalModelsConnectRejectsStaleHostState(t *testing.T) {
	stateDir, _, env := connectFixture(t)
	var out bytes.Buffer
	if err := runLocalModelsConnect("opencode", stateDir, env, false, false, false, nil, &out, time.Now()); err == nil || !strings.Contains(err.Error(), "no local model is running") {
		t.Fatalf("stale host state: %v", err)
	}
	if err := runLocalModelsConnectWithHostCheck("opencode", stateDir, env, false, false, false, nil, &out, time.Now(),
		func(string) (bool, int) { return true, os.Getpid() + 1 }); err == nil || !strings.Contains(err.Error(), "no local model is running") {
		t.Fatalf("mismatched lock PID: %v", err)
	}
}

func testRunLocalModelsConnect(name, stateDir string, env harnessEnv, write, yes, replace bool, in io.Reader, out io.Writer, now time.Time) error {
	return runLocalModelsConnectWithHostCheck(name, stateDir, env, write, yes, replace, in, out, now,
		func(string) (bool, int) { return true, os.Getpid() })
}
