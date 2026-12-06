package cmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	svcports "github.com/aceteam-ai/citadel-cli/services"
	"gopkg.in/yaml.v3"
)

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
		{Name: "llamacpp", ExtraArgs: extraArgsFixture},
		{Name: "vllm"},
		{Name: "bonsai", ExtraArgs: []string{"--host", "x"}},
	}}
	byName := extraArgsByService(manifest)
	if len(byName) != 2 || byName["vllm"] != "" {
		t.Fatalf("byName = %v", byName)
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
	buf.Reset()
	printExtraArgsSection(&buf, nil)
	if buf.Len() != 0 {
		t.Errorf("nothing configured must print nothing, got %q", buf.String())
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
