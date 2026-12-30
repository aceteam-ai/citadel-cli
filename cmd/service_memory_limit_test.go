package cmd

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	svcports "github.com/aceteam-ai/citadel-cli/services"
	"gopkg.in/yaml.v3"
)

const cmdMemLimitVar = "CITADEL_LLAMACPP_MEM_LIMIT"

func memLimitEnvValue(env []string, key string) (string, int) {
	value, n := "", 0
	for _, e := range env {
		if k, v, _ := strings.Cut(e, "="); k == key {
			value, n = v, n+1
		}
	}
	return value, n
}

// A manifest rewrite must keep memory_limit (the #528/#850 field-drop failure
// mode), and an unset value must not appear at all.
func TestServiceMemoryLimitSurvivesManifestRoundTrip(t *testing.T) {
	src := "node:\n  name: n\nservices:\n  - name: llamacpp\n    compose_file: ./services/llamacpp.yml\n    memory_limit: 20g\n"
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
	if back.Services[0].MemoryLimit != "20g" {
		t.Fatalf("memory_limit dropped on round trip:\n%s", out)
	}
	out, _ = yaml.Marshal(Service{Name: "llamacpp"})
	if strings.Contains(string(out), "memory_limit") {
		t.Fatalf("unset memory_limit leaked into the manifest:\n%s", out)
	}
}

func TestComposeEnvForStrictServiceStartMemoryLimit(t *testing.T) {
	t.Setenv("CITADEL_WORKSPACE", t.TempDir())
	t.Setenv(cmdMemLimitVar, "1")

	env, err := composeEnvForStrictServiceStart("llamacpp", Service{Name: "llamacpp", MemoryLimit: "20g"}, nil, svcports.ModelStoreConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if v, n := memLimitEnvValue(env, cmdMemLimitVar); v != "21474836480" || n != 1 {
		t.Fatalf("memory cap = %q (%d entries), want one 21474836480", v, n)
	}
	if !strings.HasPrefix(env[len(env)-1], svcports.EnvLlamacppExtraArgs+"=") {
		t.Fatalf("extra-args entry is no longer last: %v", env[len(env)-1])
	}

	env, err = composeEnvForStrictServiceStart("llamacpp", Service{Name: "llamacpp"}, nil, svcports.ModelStoreConfig{})
	if v, n := memLimitEnvValue(env, cmdMemLimitVar); err != nil || v != "" || n != 1 {
		t.Fatalf("unset must pin one explicit empty entry over the ambient value: %q %d %v", v, n, err)
	}

	for _, tc := range []struct{ svc, value string }{
		{"llamacpp", "20"},
		{"llamacpp", "100m"},
		{"vllm", "20g"},
	} {
		if _, err := composeEnvForStrictServiceStart(tc.svc, Service{Name: tc.svc, MemoryLimit: tc.value}, nil, svcports.ModelStoreConfig{}); err == nil || !strings.Contains(err.Error(), "memory_limit") {
			t.Errorf("%s %q: want a refusal naming memory_limit, got %v", tc.svc, tc.value, err)
		}
	}
}

func TestComposeEnvForServiceValuesMemoryLimitBestEffort(t *testing.T) {
	t.Setenv("CITADEL_WORKSPACE", t.TempDir())
	env := composeEnvForServiceValues("llamacpp", Service{Name: "llamacpp", MemoryLimit: "8g"}, svcports.ModelStoreConfig{})
	if v, n := memLimitEnvValue(env, cmdMemLimitVar); v != "8589934592" || n != 1 {
		t.Fatalf("memory cap = %q (%d)", v, n)
	}
	out := captureLogOutput(t, func() {
		env = composeEnvForServiceValues("llamacpp", Service{Name: "llamacpp", MemoryLimit: "8"}, svcports.ModelStoreConfig{})
	})
	if v, n := memLimitEnvValue(env, cmdMemLimitVar); v != "" || n != 1 {
		t.Fatalf("refused value must degrade to an explicit empty entry: %q (%d)", v, n)
	}
	if !strings.Contains(out, "memory_limit") || !strings.Contains(out, "llamacpp") {
		t.Errorf("refusal log does not name the field and service: %q", out)
	}
}

func TestRequireComposeConsumesMemoryLimitForHost(t *testing.T) {
	t.Setenv("CITADEL_NODE_DIR", "")
	servicesDir := filepath.Join(t.TempDir(), "services")
	if err := os.MkdirAll(servicesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(servicesDir, "bonsai.yml")
	current := svcports.ServiceMap["bonsai"]
	gpu := func() int { return 1 }

	if err := os.WriteFile(path, []byte(current), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := requireComposeConsumesMemoryLimitForHost("bonsai", path, "linux", gpu, ""); err != nil {
		t.Fatalf("current template refused: %v", err)
	}

	// The previous release's template is a known hash and is upgraded in place.
	start := strings.Index(current, "    # Manifest memory_limit (citadel-cli#2171)")
	end := strings.Index(current, "    memswap_limit: ${CITADEL_BONSAI_MEM_LIMIT:-0}\n")
	if start < 0 || end < 0 {
		t.Fatal("memory_limit block not found in the bonsai template")
	}
	old := current[:start] + current[end+len("    memswap_limit: ${CITADEL_BONSAI_MEM_LIMIT:-0}\n"):]
	sum := sha256.Sum256([]byte(old))
	if !svcports.KnownComposeHashes["bonsai"][hex.EncodeToString(sum[:])] {
		t.Fatal("the pre-#2171 bonsai template is not a known hash")
	}
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := requireComposeConsumesMemoryLimitForHost("bonsai", path, "linux", gpu, ""); err != nil {
		t.Fatalf("unedited stale template must be refreshed: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != current {
		t.Fatal("stale template was not upgraded to the current one")
	}

	edited := old + "# operator edit\n"
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := requireComposeConsumesMemoryLimitForHost("bonsai", path, "linux", gpu, ""); err == nil || !strings.Contains(err.Error(), "hand-edited") {
		t.Fatalf("hand-edited file must be refused: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != edited {
		t.Fatal("hand-edited file was modified")
	}
}
