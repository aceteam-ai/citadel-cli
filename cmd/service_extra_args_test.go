package cmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	svcports "github.com/aceteam-ai/citadel-cli/services"
	"gopkg.in/yaml.v3"
)

// captureLogOutput runs fn with the console debug channel captured (the same
// sink Log prints to under --debug), and returns everything Log wrote (#2218:
// pinning the best-effort extra_args refusal/ignore logs without scraping the
// dated log file).
func captureLogOutput(t *testing.T, fn func()) string {
	t.Helper()
	oldDebug, oldStderr := debugMode, debugToStderr
	debugMode, debugToStderr = true, true
	t.Cleanup(func() { debugMode, debugToStderr = oldDebug, oldStderr })
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	realStderr := os.Stderr
	os.Stderr = w
	captured := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(r)
		captured <- string(data)
	}()
	fn()
	os.Stderr = realStderr
	w.Close()
	return <-captured
}

var extraArgsFixture = []string{"--jinja", "-c", "65536", "-ot", "per_layer_token_embd=CPU", "--n-cpu-moe", "20"}

// A manifest rewrite (writeManifest does a full struct round-trip) must keep
// extra_args: the #528/#850 field-drop failure mode.
func TestServiceExtraArgsSurviveManifestRoundTrip(t *testing.T) {
	src := "node:\n  name: n\nservices:\n  - name: llamacpp\n    compose_file: ./services/llamacpp.yml\n" +
		"    extra_args: [\"--jinja\", \"-c\", \"65536\", \"-ot\", \"per_layer_token_embd=CPU\", \"--n-cpu-moe\", \"20\"]\n"
	var m CitadelManifest
	if err := yaml.Unmarshal([]byte(src), &m); err != nil {
		t.Fatal(err)
	}
	out, err := yaml.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var back CitadelManifest
	if err := yaml.Unmarshal(out, &back); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(back.Services[0].ExtraArgs, extraArgsFixture) {
		t.Fatalf("extra_args dropped on round trip: %+v\n%s", back.Services[0], out)
	}
	// An unset field must not appear at all.
	out, _ = yaml.Marshal(Service{Name: "llamacpp"})
	if strings.Contains(string(out), "extra_args") {
		t.Fatalf("unset extra_args leaked into the manifest:\n%s", out)
	}
}

func TestComposeEnvForStrictServiceStartExtraArgs(t *testing.T) {
	t.Setenv("CITADEL_WORKSPACE", t.TempDir())
	t.Setenv(svcports.EnvLlamacppExtraArgs, "--host 0.0.0.0")

	env, err := composeEnvForStrictServiceStart("llamacpp", Service{Name: "llamacpp", ExtraArgs: extraArgsFixture}, nil, svcports.ModelStoreConfig{})
	if err != nil {
		t.Fatal(err)
	}
	want := svcports.EnvLlamacppExtraArgs + "=" + strings.Join(extraArgsFixture, " ")
	if env[len(env)-1] != want {
		t.Fatalf("last entry = %q, want %q", env[len(env)-1], want)
	}
	n := 0
	for _, e := range env {
		if strings.HasPrefix(e, svcports.EnvLlamacppExtraArgs+"=") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d extra-args entries; the ambient value must be replaced", n)
	}

	// Unset manifest value still pins an explicit empty value over the ambient one.
	env, err = composeEnvForStrictServiceStart("llamacpp", Service{Name: "llamacpp"}, nil, svcports.ModelStoreConfig{})
	if err != nil || env[len(env)-1] != svcports.EnvLlamacppExtraArgs+"=" {
		t.Fatalf("unset: %q %v", env[len(env)-1], err)
	}

	for _, tc := range []struct {
		svc  string
		args []string
		flag string
	}{
		{"llamacpp", []string{"--host", "0.0.0.0"}, "--host"},
		{"llamacpp", []string{"--port", "1"}, "--port"},
		{"bonsai", []string{"--api-key", "k"}, "--api-key"},
		{"llamacpp", []string{"-md", "/etc/passwd"}, "-md"},
		{"llamacpp", []string{"-ot", "x=CUDA0"}, "CUDA0"},
		{"vllm", []string{"--jinja"}, "vllm"},
	} {
		_, err := composeEnvForStrictServiceStart(tc.svc, Service{Name: tc.svc, ExtraArgs: tc.args}, nil, svcports.ModelStoreConfig{})
		if err == nil || !strings.Contains(err.Error(), tc.flag) {
			t.Errorf("%s %v: want a refusal naming %q, got %v", tc.svc, tc.args, tc.flag, err)
		}
	}
}

func TestComposeEnvForServiceValuesExtraArgsBestEffort(t *testing.T) {
	t.Setenv("CITADEL_WORKSPACE", t.TempDir())
	t.Setenv(svcports.EnvBonsaiExtraArgs, "--host 0.0.0.0")
	env := composeEnvForServiceValues("bonsai", Service{Name: "bonsai", ExtraArgs: []string{"-c", "4096"}}, svcports.ModelStoreConfig{})
	if env[len(env)-1] != svcports.EnvBonsaiExtraArgs+"=-c 4096" {
		t.Fatalf("last entry = %q", env[len(env)-1])
	}
	env = composeEnvForServiceValues("bonsai", Service{Name: "bonsai", ExtraArgs: []string{"--host", "x"}}, svcports.ModelStoreConfig{})
	if env[len(env)-1] != svcports.EnvBonsaiExtraArgs+"=" {
		t.Fatalf("refused list must degrade to an explicit empty value, got %q", env[len(env)-1])
	}
}

// TestComposeEnvForServiceValuesLogsExtraArgsRefusal pins aceteam-ai/
// citadel-cli#2218 review item 3: the best-effort start path (control center,
// module update, port-drift recreate all build their env through
// composeEnvForServiceValues) must LOG a refused extra_args list -- naming the
// service and the offending flag -- instead of dropping it silently.
func TestComposeEnvForServiceValuesLogsExtraArgsRefusal(t *testing.T) {
	t.Setenv("CITADEL_WORKSPACE", t.TempDir())
	out := captureLogOutput(t, func() {
		env := composeEnvForServiceValues("llamacpp", Service{Name: "llamacpp", ExtraArgs: []string{"--host", "0.0.0.0"}}, svcports.ModelStoreConfig{})
		if env[len(env)-1] != svcports.EnvLlamacppExtraArgs+"=" {
			t.Errorf("refused list must degrade to an explicit empty value, got %q", env[len(env)-1])
		}
	})
	if !strings.Contains(out, "extra_args") || !strings.Contains(out, "llamacpp") || !strings.Contains(out, "--host") {
		t.Errorf("refusal log does not name the service and the offending flag: %q", out)
	}
	// A valid list logs no extra_args warning at all.
	out = captureLogOutput(t, func() {
		composeEnvForServiceValues("llamacpp", Service{Name: "llamacpp", ExtraArgs: extraArgsFixture}, svcports.ModelStoreConfig{})
	})
	if strings.Contains(out, "extra_args") {
		t.Errorf("a valid list must not log an extra_args warning: %q", out)
	}
}

// TestWarnComposeIgnoresExtraArgs pins aceteam-ai/citadel-cli#2218 review item 3:
// a best-effort start path with VALID extra_args against a compose file that
// fails ComposeConsumesExtraArgs logs a warning that the args are NOT applied.
func TestWarnComposeIgnoresExtraArgs(t *testing.T) {
	svc := Service{Name: "llamacpp", ExtraArgs: extraArgsFixture}
	consuming := "services:\n  llamacpp:\n    command: --host 0.0.0.0 ${" + svcports.EnvLlamacppExtraArgs + ":-}\n"
	notConsuming := "services:\n  llamacpp:\n    command: --host 0.0.0.0 --port 8080\n"

	out := captureLogOutput(t, func() {
		warnComposeIgnoresExtraArgs("llamacpp", svc, notConsuming)
	})
	if !strings.Contains(out, "llamacpp") || !strings.Contains(out, svcports.EnvLlamacppExtraArgs) || !strings.Contains(out, "NOT applied") {
		t.Errorf("ignored-list warning does not name the service and variable: %q", out)
	}

	// No warning when the compose file interpolates the variable, when the
	// content could not be resolved, when the list is unset, or when the list
	// is refused (that refusal is logged by composeEnvForServiceValues).
	out = captureLogOutput(t, func() {
		warnComposeIgnoresExtraArgs("llamacpp", svc, consuming)
		warnComposeIgnoresExtraArgs("llamacpp", svc, "")
		warnComposeIgnoresExtraArgs("llamacpp", Service{Name: "llamacpp"}, notConsuming)
		warnComposeIgnoresExtraArgs("llamacpp", Service{Name: "llamacpp", ExtraArgs: []string{"--host", "x"}}, notConsuming)
	})
	if strings.Contains(out, "extra_args") {
		t.Errorf("no warning expected in these cases, got: %q", out)
	}
}

func TestExtraArgsSummary(t *testing.T) {
	if got := extraArgsSummary(Service{Name: "llamacpp"}); got != "" {
		t.Errorf("unset = %q", got)
	}
	got := extraArgsSummary(Service{Name: "llamacpp", ExtraArgs: extraArgsFixture})
	if got != "--jinja -c 65536 -ot per_layer_token_embd=CPU --n-cpu-moe 20" {
		t.Errorf("valid = %q", got)
	}
	got = extraArgsSummary(Service{Name: "llamacpp", ExtraArgs: []string{"--port", "9"}})
	if !strings.HasPrefix(got, "REFUSED") || !strings.Contains(got, "--port") {
		t.Errorf("refused = %q", got)
	}
}

func TestExtraArgsShownInServicesOutput(t *testing.T) {
	manifest := &CitadelManifest{Services: []Service{
		{Name: "llamacpp", Type: "docker", ExtraArgs: extraArgsFixture},
		{Name: "vllm"},
		{Name: "bonsai", Type: "docker", ExtraArgs: []string{"--host", "x"}},
	}}
	byName := extraArgsByService(manifest)
	if len(byName) != 2 {
		t.Fatalf("byName = %v", byName)
	}
	if _, ok := byName["vllm"]; ok {
		t.Errorf("a service without extra_args must not appear: %v", byName)
	}
	if byName["llamacpp"].category != extraArgsApplied {
		t.Errorf("llamacpp category = %v, want applied", byName["llamacpp"].category)
	}
	if byName["bonsai"].category != extraArgsRefused {
		t.Errorf("bonsai category = %v, want refused", byName["bonsai"].category)
	}

	rows := []serviceRow{
		{name: "llamacpp", kind: "service", note: "heavy+idle"},
		{name: "vllm", kind: "service"},
		{name: "llamacpp", kind: "app"},
	}
	annotateExtraArgs(rows, byName)
	if rows[0].note != "heavy+idle, extra_args: --jinja -c 65536 -ot per_layer_token_embd=CPU --n-cpu-moe 20" {
		t.Errorf("note = %q", rows[0].note)
	}
	if rows[1].note != "" || rows[2].note != "" {
		t.Errorf("unrelated rows annotated: %+v", rows)
	}

	var buf bytes.Buffer
	printExtraArgsSection(&buf, byName)
	out := buf.String()
	if !strings.Contains(out, "bonsai: REFUSED") || !strings.Contains(out, "llamacpp: --jinja -c 65536") {
		t.Errorf("section = %q", out)
	}
	// #2218: the refused entry must not sit under the "applied" heading.
	applied := sectionOf(out, "Effective extra_args")
	if strings.Contains(applied, "REFUSED") {
		t.Errorf("refused entry listed under the applied heading: %q", applied)
	}
	refused := sectionOf(out, "Refused extra_args")
	if !strings.Contains(refused, "bonsai: REFUSED") || strings.Contains(refused, "llamacpp") {
		t.Errorf("refused section = %q", refused)
	}
	buf.Reset()
	printExtraArgsSection(&buf, nil)
	if buf.Len() != 0 {
		t.Errorf("nothing configured must print nothing, got %q", buf.String())
	}
}

// sectionOf returns the text of one labeled block up to the next section (each
// section is preceded by a blank line), for the heading-separation assertions
// above.
func sectionOf(out, header string) string {
	idx := strings.Index(out, header)
	if idx < 0 {
		return ""
	}
	rest := out[idx:]
	if next := strings.Index(rest, "\n\n"); next >= 0 {
		return rest[:next]
	}
	return rest
}

// TestExtraArgsNativeEntryLabeledSeparately pins aceteam-ai/citadel-cli#2218
// item 5: a service that resolves to native never gets its extra_args applied,
// so it must not be listed under "applied at the next start".
func TestExtraArgsNativeEntryLabeledSeparately(t *testing.T) {
	entry, ok := extraArgsEntryFor(Service{Name: "llamacpp", Type: "native", ExtraArgs: extraArgsFixture})
	if !ok || entry.category != extraArgsNative {
		t.Fatalf("explicit native service = %+v, %v", entry, ok)
	}
	if entry.text != strings.Join(extraArgsFixture, " ") {
		t.Errorf("native text = %q", entry.text)
	}
	if _, ok := extraArgsEntryFor(Service{Name: "llamacpp", Type: "native"}); ok {
		t.Error("a native service without extra_args must not appear")
	}
	// A refusal wins over the native category: the list is refused either way.
	if entry, ok := extraArgsEntryFor(Service{Name: "llamacpp", Type: "native", ExtraArgs: []string{"--host", "x"}}); !ok || entry.category != extraArgsRefused {
		t.Errorf("refused native = %+v, %v", entry, ok)
	}

	byName := map[string]extraArgsEntry{
		"llamacpp": {text: strings.Join(extraArgsFixture, " "), category: extraArgsNative},
	}
	var buf bytes.Buffer
	printExtraArgsSection(&buf, byName)
	out := buf.String()
	if strings.Contains(out, "Effective extra_args") {
		t.Errorf("native entry listed under the applied heading: %q", out)
	}
	if !strings.Contains(out, "resolve to native") || !strings.Contains(out, "llamacpp: --jinja") {
		t.Errorf("native section = %q", out)
	}
	if note := extraArgsNote(byName["llamacpp"]); !strings.Contains(note, "not applied") {
		t.Errorf("note = %q", note)
	}
}

func TestRequireComposeConsumesExtraArgs(t *testing.T) {
	servicesDir := filepath.Join(t.TempDir(), "services")
	if err := os.MkdirAll(servicesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(servicesDir, "bonsai.yml")
	current := svcports.ServiceMap["bonsai"]

	if err := os.WriteFile(path, []byte(current), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := requireComposeConsumesExtraArgs("bonsai", path); err != nil {
		t.Fatalf("current template refused: %v", err)
	}

	// A known older citadel-written template is upgraded in place.
	old := strings.Replace(current, "      ${"+svcports.EnvBonsaiExtraArgs+":-}\n", "", 1)
	sum := sha256.Sum256([]byte(old))
	hash := hex.EncodeToString(sum[:])
	svcports.KnownComposeHashes["bonsai"][hash] = true
	t.Cleanup(func() { delete(svcports.KnownComposeHashes["bonsai"], hash) })
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := requireComposeConsumesExtraArgs("bonsai", path); err != nil {
		t.Fatalf("unedited stale template must be refreshed: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != current {
		t.Fatal("stale template was not upgraded to the current one")
	}

	// A hand-edited file is refused and left alone.
	edited := old + "# operator edit\n"
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := requireComposeConsumesExtraArgs("bonsai", path); err == nil || !strings.Contains(err.Error(), "hand-edited") {
		t.Fatalf("hand-edited file must be refused: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != edited {
		t.Fatal("hand-edited file was modified")
	}
}

// TestRequireComposeConsumesExtraArgsForHost_UnknownGPUKeepsCPUVariant pins
// aceteam-ai/citadel-cli#2218 item 6: with unknown GPU evidence the start path
// upgrades an unedited old CPU-variant template instead of mislabeling it as a
// hand-edited file. The hermetic core injects goos and the GPU probe.
func TestRequireComposeConsumesExtraArgsForHost_UnknownGPUKeepsCPUVariant(t *testing.T) {
	t.Setenv("CITADEL_NODE_DIR", "")
	servicesDir := filepath.Join(t.TempDir(), "services")
	if err := os.MkdirAll(servicesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(servicesDir, "llamacpp.yml")

	// The pre-#2200 CPU variant citadel itself wrote: the current CPU template
	// with the extra-args line dropped, registered as a known historical hash.
	cpu, err := os.ReadFile(filepath.Join("..", "services", "compose", "llamacpp.darwin.yml"))
	if err != nil {
		t.Fatal(err)
	}
	old := strings.Replace(string(cpu), "      ${"+svcports.EnvLlamacppExtraArgs+":-}\n", "", 1)
	if old == string(cpu) {
		t.Fatal("test fixture did not remove the extra-args line")
	}
	sum := sha256.Sum256([]byte(old))
	oldHash := hex.EncodeToString(sum[:])
	svcports.KnownComposeHashes["llamacpp"][oldHash] = true
	t.Cleanup(func() { delete(svcports.KnownComposeHashes["llamacpp"], oldHash) })
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}

	// Unknown GPU evidence (negative count) on linux: the existing flavor is
	// preserved, so the stale CPU variant must be refreshed as the same flavor.
	if err := requireComposeConsumesExtraArgsForHost("llamacpp", path, "linux", func() int { return -1 }, ""); err != nil {
		t.Fatalf("stale unedited CPU variant must be refreshed, got: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(cpu) {
		t.Fatal("the stale CPU variant was not upgraded to the current CPU template")
	}

	// A genuinely hand-edited CPU variant (unknown hash) is still refused.
	edited := old + "# operator edit\n"
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := requireComposeConsumesExtraArgsForHost("llamacpp", path, "linux", func() int { return -1 }, ""); err == nil {
		t.Fatal("a hand-edited CPU variant must be refused")
	}
	if got, _ := os.ReadFile(path); string(got) != edited {
		t.Fatal("a hand-edited CPU variant was modified")
	}
}
