package services

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseMemoryLimit(t *testing.T) {
	ok := map[string]int64{
		"":      0,
		"512m":  512 << 20,
		"512M":  512 << 20,
		"20g":   20 << 30,
		"20G":   20 << 30,
		"20gb":  20 << 30,
		"20GiB": 20 << 30,
		"1t":    1 << 40,
	}
	for in, want := range ok {
		got, err := ParseMemoryLimit("llamacpp", in)
		if err != nil || got != want {
			t.Errorf("ParseMemoryLimit(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{
		"20",            // no unit: never read as bytes
		"20k",           // unit not offered
		"0g",            // zero
		"-1g",           // negative
		"1.5g",          // fractional
		"511m",          // below the minimum
		"20 g",          // space
		"20g --rm",      // trailing text
		"${X}",          // interpolation
		"9999999t",      // overflow
		"1025t",         // above the bound
		"20gibibytes",   // junk suffix
		"20g\nfoo: bar", // newline
	} {
		if _, err := ParseMemoryLimit("llamacpp", bad); err == nil {
			t.Errorf("ParseMemoryLimit(%q) accepted", bad)
		}
	}
	if _, err := ParseMemoryLimit("vllm", "20g"); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Errorf("an unsupported service must refuse a set memory_limit: %v", err)
	}
	if _, err := ParseMemoryLimit("vllm", ""); err != nil {
		t.Errorf("an unsupported service with no memory_limit must not error: %v", err)
	}
}

func TestMemoryLimitComposeEnv(t *testing.T) {
	const name = "CITADEL_LLAMACPP_MEM_LIMIT"
	base := []string{"A=1", name + "=999", "B=2", name + "=1"}

	env, err := MemoryLimitComposeEnv(base, "llamacpp", "20g")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"A=1", "B=2", name + "=21474836480"}; !slices.Equal(env, want) {
		t.Fatalf("env = %v, want %v", env, want)
	}
	if base[1] != name+"=999" {
		t.Fatal("input env was mutated")
	}

	// Unset: one explicit empty entry, so an ambient value cannot cap or
	// uncap the engine.
	env, err = MemoryLimitComposeEnv(base, "llamacpp", "")
	if err != nil || !slices.Equal(env, []string{"A=1", "B=2", name + "="}) {
		t.Fatalf("unset env = %v, %v", env, err)
	}

	// Invalid: the same safe empty entry plus an error.
	env, err = MemoryLimitComposeEnv(base, "llamacpp", "20")
	if err == nil || !slices.Equal(env, []string{"A=1", "B=2", name + "="}) {
		t.Fatalf("invalid env = %v, %v", env, err)
	}

	// A service that does not honor the field: unchanged, error only if set.
	other := []string{"A=1"}
	if env, err := MemoryLimitComposeEnv(other, "vllm", ""); err != nil || !slices.Equal(env, other) {
		t.Fatalf("vllm unset = %v, %v", env, err)
	}
	if _, err := MemoryLimitComposeEnv(other, "vllm", "20g"); err == nil {
		t.Fatal("vllm with memory_limit must error")
	}
}

// TestEveryMemoryLimitServiceTemplateConsumesTheVariable pins that each
// service that honors memory_limit sets both mem_limit and memswap_limit from
// its variable (CUDA template and the CPU variant), and that no other embedded
// template reads one.
func TestEveryMemoryLimitServiceTemplateConsumesTheVariable(t *testing.T) {
	for _, svc := range MemoryLimitServices() {
		if !ComposeConsumesMemoryLimit(ServiceMap[svc], svc) {
			t.Errorf("ServiceMap[%q] does not set mem_limit and memswap_limit from its variable", svc)
		}
	}
	raw, err := os.ReadFile(filepath.Join("compose", "llamacpp.darwin.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !ComposeConsumesMemoryLimit(string(raw), "llamacpp") {
		t.Error("llamacpp CPU variant does not consume its memory-cap variable")
	}
	for name, content := range ServiceMap {
		if _, ok := MemoryLimitEnvVarName(name); ok {
			continue
		}
		if strings.Contains(content, "_MEM_LIMIT") {
			t.Errorf("%s template references a memory-cap variable but does not honor memory_limit", name)
		}
	}
}

func TestComposeConsumesMemoryLimit(t *testing.T) {
	both := "services:\n  llamacpp:\n    mem_limit: ${CITADEL_LLAMACPP_MEM_LIMIT:-0}\n    memswap_limit: ${CITADEL_LLAMACPP_MEM_LIMIT:-0}\n"
	cases := []struct {
		name    string
		content string
		want    bool
	}{
		{"both keys", both, true},
		{"mem_limit only (would leave swap)", "services:\n  llamacpp:\n    mem_limit: ${CITADEL_LLAMACPP_MEM_LIMIT:-0}\n", false},
		{"literal limit", "services:\n  llamacpp:\n    mem_limit: 8g\n    memswap_limit: 8g\n", false},
		{"other service's variable", strings.ReplaceAll(both, "LLAMACPP", "BONSAI"), false},
		{"comment only", "# ${CITADEL_LLAMACPP_MEM_LIMIT:-0}\nservices:\n  llamacpp:\n    image: x\n", false},
		{"unparseable", "services: [", false},
	}
	for _, tc := range cases {
		if got := ComposeConsumesMemoryLimit(tc.content, "llamacpp"); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
	if ComposeConsumesMemoryLimit(both, "vllm") {
		t.Error("a service that does not honor memory_limit never consumes it")
	}
}

func TestIsConditionalMemoryLimit(t *testing.T) {
	for _, svc := range MemoryLimitServices() {
		v, _ := MemoryLimitComposeValue(svc)
		if !IsConditionalMemoryLimit(v) || !IsConditionalMemoryLimit(" "+v+" ") {
			t.Errorf("%s interpolation %q not recognized", svc, v)
		}
	}
	for _, v := range []any{"8g", "${CITADEL_LLAMACPP_MEM_LIMIT:-8g}", "${OTHER_MEM_LIMIT:-0}", 0, nil} {
		if IsConditionalMemoryLimit(v) {
			t.Errorf("%v must not count as the conditional cap", v)
		}
	}
}
