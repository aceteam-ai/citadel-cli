package services

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestValidateExtraArgsAcceptsIssueExample(t *testing.T) {
	args := []string{"--jinja", "-c", "65536", "-ot", "per_layer_token_embd=CPU", "--n-cpu-moe", "20"}
	got, err := ValidateExtraArgs("llamacpp", args)
	if err != nil {
		t.Fatalf("issue example refused: %v", err)
	}
	if !slices.Equal(got, args) {
		t.Fatalf("args changed: %v", got)
	}
	if s := EffectiveExtraArgs("llamacpp", args); s != "--jinja -c 65536 -ot per_layer_token_embd=CPU --n-cpu-moe 20" {
		t.Fatalf("effective args = %q", s)
	}
}

func TestValidateExtraArgsAcceptsEveryAllowlistedFlag(t *testing.T) {
	cases := [][]string{
		{"-ngl", "99"}, {"--n-gpu-layers", "-1"}, {"--gpu-layers", "all"}, {"-ngl", "auto"},
		{"-c", "0"}, {"--ctx-size", "8192"},
		{"--jinja"},
		{"--n-cpu-moe", "20"}, {"-ncmoe", "4"},
		{"--cpu-moe"}, {"-cmoe"},
		{"--moe-cache-mib", "2048"},
		{"-ot", "blk.[0-9]+.ffn_.*_exps.=CPU"}, {"--override-tensor", "a=CPU,b.*=CPU"},
		{"-fa", "on"}, {"--flash-attn", "off"}, {"-fa", "auto"},
		{"--spec-type", "draft-mtp"}, {"--spec-draft-n-max", "4"},
		{"-md", "/models/draft.gguf"}, {"--model-draft", "/models/sub/draft-Q4_K_M.gguf"}, {"--mmproj", "/models/mmproj-f16.gguf"},
		{"--cache-type-k", "q8_0"}, {"-ctk", "f16"}, {"--cache-type-v", "q4_0"}, {"-ctv", "bf16"},
		{"--load-mode", "mmap"},
		// #2218: the identifier check refused these valid llama.cpp shapes
		// (--load-mode combinations and comma-separated --spec-type lists).
		{"--load-mode", "mmap+mlock"},
		{"--load-mode", "mmap,mlock"},
		{"--spec-type", "draft-mtp,draft-eagle"},
		{"--spec-type", "draft-mtp,draft-eagle,ngram"},
	}
	for _, args := range cases {
		for _, svc := range []string{"llamacpp", "bonsai"} {
			if _, err := ValidateExtraArgs(svc, args); err != nil {
				t.Errorf("%s %v refused: %v", svc, args, err)
			}
		}
	}
}

func TestValidateExtraArgsRefusals(t *testing.T) {
	cases := []struct {
		name    string
		service string
		args    []string
		want    string // substring of the error; must name the flag/value
	}{
		{"listen address", "llamacpp", []string{"--host", "0.0.0.0"}, "--host"},
		{"listen address inline", "llamacpp", []string{"--host=0.0.0.0"}, "--host is refused"},
		{"port", "llamacpp", []string{"--port", "9"}, "--port"},
		{"api key", "llamacpp", []string{"--api-key", "x"}, "--api-key"},
		{"api key file", "llamacpp", []string{"--api-key-file", "/models/k"}, "--api-key-file"},
		{"model path", "llamacpp", []string{"-m", "/etc/passwd"}, "-m"},
		{"model long", "llamacpp", []string{"--model", "/models/x.gguf"}, "--model"},
		{"hf download", "llamacpp", []string{"-hf", "org/repo"}, "-hf"},
		{"lora loads code", "llamacpp", []string{"--lora", "/models/a.gguf"}, "--lora"},
		{"unknown flag", "llamacpp", []string{"--made-up-flag"}, "--made-up-flag"},
		{"unknown short with equals", "llamacpp", []string{"-c=5"}, "-c=5"},
		{"equals form", "llamacpp", []string{"--ctx-size=8192"}, "--ctx-size=8192"},
		{"equals form model", "llamacpp", []string{"--mmproj=/models/p.gguf"}, "--mmproj=/models/p.gguf"},
		{"bare flash-attn", "llamacpp", []string{"-fa"}, "-fa"},
		{"flash-attn before flag", "llamacpp", []string{"-fa", "--jinja"}, "--jinja"},
		{"stray positional", "llamacpp", []string{"hello"}, "hello"},
		{"draft outside models", "llamacpp", []string{"-md", "/etc/passwd"}, "-md"},
		{"draft traversal", "llamacpp", []string{"--model-draft", "/models/../etc/passwd"}, "--model-draft"},
		{"draft relative", "llamacpp", []string{"-md", "draft.gguf"}, "-md"},
		{"draft models-prefix sibling", "llamacpp", []string{"-md", "/models-evil/x.gguf"}, "-md"},
		{"draft dir itself", "llamacpp", []string{"-md", "/models/"}, "-md"},
		{"mmproj outside models", "llamacpp", []string{"--mmproj", "/tmp/p.gguf"}, "--mmproj"},
		{"mmproj unclean", "llamacpp", []string{"--mmproj", "/models//p.gguf"}, "--mmproj"},
		{"override to GPU", "llamacpp", []string{"-ot", "blk.1.ffn=CUDA0"}, "CUDA0"},
		{"override mixed target", "llamacpp", []string{"--override-tensor", "a=CPU,b=CUDA0"}, "CUDA0"},
		{"override lowercase cpu", "llamacpp", []string{"-ot", "a=cpu"}, "cpu"},
		{"override no target", "llamacpp", []string{"-ot", "tensor"}, "tensor"},
		{"override pipe", "llamacpp", []string{"-ot", "a|b=CPU"}, "a|b=CPU"},
		{"override dash pattern", "llamacpp", []string{"-ot", "--host=CPU"}, "--host"},
		{"missing value", "llamacpp", []string{"-c"}, "-c"},
		{"bad int", "llamacpp", []string{"-c", "lots"}, "lots"},
		{"negative ctx", "llamacpp", []string{"-c", "-1"}, "-1"},
		{"bad ngl", "llamacpp", []string{"-ngl", "many"}, "many"},
		{"bad cache type", "llamacpp", []string{"-ctk", "q9"}, "q9"},
		{"bad ident", "llamacpp", []string{"--spec-type", "Draft MTP"}, "Draft"},
		{"switch with value", "llamacpp", []string{"--jinja", "false"}, "false"},
		{"bad flash value", "llamacpp", []string{"--flash-attn", "maybe"}, "maybe"},
		{"whitespace entry", "llamacpp", []string{"-c 4096"}, "-c 4096"},
		{"empty entry", "llamacpp", []string{""}, "empty"},
		{"shell quote", "llamacpp", []string{"--spec-type", "a'b"}, "a'b"},
		{"dollar", "llamacpp", []string{"--spec-type", "$HOME"}, "$HOME"},
		{"semicolon", "llamacpp", []string{"--jinja;"}, ";"},
		{"redirect", "llamacpp", []string{"--load-mode", ">x"}, ">"},
		{"unsupported service", "vllm", []string{"--jinja"}, "vllm"},
		{"unsupported ollama", "ollama", []string{"-c", "1"}, "ollama"},
		// #2218: an empty list element is not a valid identifier either.
		{"empty list element", "llamacpp", []string{"--spec-type", "draft-mtp,"}, "draft-mtp,"},
		{"double comma", "llamacpp", []string{"--spec-type", "draft-mtp,,draft-eagle"}, "draft-mtp,,draft-eagle"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateExtraArgs(tc.service, tc.args)
			if err == nil {
				t.Fatalf("%v was accepted", tc.args)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not name %q", err, tc.want)
			}
		})
	}
}

func TestValidateExtraArgsLimits(t *testing.T) {
	many := make([]string, maxExtraArgs+1)
	for i := range many {
		many[i] = "--jinja"
	}
	if _, err := ValidateExtraArgs("llamacpp", many); err == nil {
		t.Error("too many entries accepted")
	}
	if got, err := ValidateExtraArgs("llamacpp", nil); err != nil || got != nil {
		t.Errorf("nil args = %v, %v", got, err)
	}
	if _, err := ValidateExtraArgs("vllm", nil); err != nil {
		t.Errorf("no args on an unsupported service must be fine: %v", err)
	}
}

func TestExtraArgsComposeEnv(t *testing.T) {
	ambient := []string{"PATH=/bin", EnvLlamacppExtraArgs + "=--host 0.0.0.0", "HOME=/h"}

	env, err := ExtraArgsComposeEnv(ambient, "llamacpp", []string{"--jinja", "-c", "4096"})
	if err != nil {
		t.Fatal(err)
	}
	if got := env[len(env)-1]; got != EnvLlamacppExtraArgs+"=--jinja -c 4096" {
		t.Fatalf("last entry = %q", got)
	}
	if n := countEnvKey(env, EnvLlamacppExtraArgs); n != 1 {
		t.Fatalf("%d copies of the extra-args var", n)
	}
	if len(ambient) != 3 || ambient[1] != EnvLlamacppExtraArgs+"=--host 0.0.0.0" {
		t.Fatal("input env was mutated")
	}

	// Unset manifest value: explicit empty, ambient value gone.
	env, err = ExtraArgsComposeEnv(ambient, "llamacpp", nil)
	if err != nil || env[len(env)-1] != EnvLlamacppExtraArgs+"=" || countEnvKey(env, EnvLlamacppExtraArgs) != 1 {
		t.Fatalf("unset: %v %v", env, err)
	}

	// Invalid value: error AND explicit empty, never the ambient or bad value.
	env, err = ExtraArgsComposeEnv(ambient, "bonsai", []string{"--port", "1"})
	if err == nil || env[len(env)-1] != EnvBonsaiExtraArgs+"=" {
		t.Fatalf("invalid: %v %v", env, err)
	}

	// A service that does not honor the field: env unchanged, error only if set.
	env, err = ExtraArgsComposeEnv(ambient, "vllm", nil)
	if err != nil || !slices.Equal(env, ambient) {
		t.Fatalf("vllm unset: %v %v", env, err)
	}
	if _, err = ExtraArgsComposeEnv(ambient, "vllm", []string{"--jinja"}); err == nil {
		t.Fatal("vllm with extra_args accepted")
	}
}

func countEnvKey(env []string, key string) int {
	n := 0
	for _, e := range env {
		if k, _, _ := strings.Cut(e, "="); k == key {
			n++
		}
	}
	return n
}

// commandTokens renders a template's command with the substitutions the tests
// control: LLAMACPP_MODEL and BONSAI_MODEL/BONSAI_CTX unset, and the extra-args
// variable set to extra. It mimics only the three interpolation forms these two
// templates use; docker compose itself is not invoked.
func commandTokens(t *testing.T, file, svc, extraVar, extra string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("compose", file))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Services map[string]struct {
			Command string `yaml:"command"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	cmd := doc.Services[svc].Command
	if cmd == "" {
		t.Fatalf("%s has no string command", file)
	}
	r := strings.NewReplacer(
		"${"+extraVar+":-}", extra,
		"${LLAMACPP_MODEL:+--model}", "",
		"${LLAMACPP_MODEL:+/models/}", "",
		"${LLAMACPP_MODEL}", "",
		"${BONSAI_MODEL:-Bonsai-27B-Q1_0.gguf}", "Bonsai-27B-Q1_0.gguf",
		"${BONSAI_CTX:-8192}", "8192",
		"${LLAMAMPERE_MODEL:+--model}", "",
		"${LLAMAMPERE_MODEL:+/models/}", "",
		"${LLAMAMPERE_MODEL}", "",
	)
	out := r.Replace(cmd)
	if strings.Contains(out, "${") {
		t.Fatalf("%s command has an unhandled substitution: %q", file, out)
	}
	return strings.Fields(out)
}

// TestExtraArgsRenderIntoComposeCommand pins that an unset extra-args variable
// leaves the pre-#2200 command token-for-token identical, and that a set one
// lands as the final arguments, after the fixed flags.
func TestExtraArgsRenderIntoComposeCommand(t *testing.T) {
	extra := []string{"--jinja", "-c", "65536", "-ot", "per_layer_token_embd=CPU", "--n-cpu-moe", "20"}
	cases := []struct {
		file, svc, envVar string
		fixed             []string
	}{
		{"llamacpp.yml", "llamacpp", EnvLlamacppExtraArgs, []string{"--host", "0.0.0.0", "--port", "8080"}},
		{"llamacpp.darwin.yml", "llamacpp", EnvLlamacppExtraArgs, []string{"--host", "0.0.0.0", "--port", "8080"}},
		{"llamampere.yml", "llamampere", EnvLlamAmpereExtraArgs, []string{"--host", "0.0.0.0", "--port", "8080", "--no-cache-disk"}},
		{"bonsai.yml", "bonsai", EnvBonsaiExtraArgs, []string{
			"--host", "0.0.0.0", "--port", "8080", "--model", "/models/Bonsai-27B-Q1_0.gguf",
			"-ngl", "99", "--ctx-size", "8192", "--flash-attn", "on",
			"--cache-type-k", "q4_0", "--cache-type-v", "q4_0"}},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			if got := commandTokens(t, tc.file, tc.svc, tc.envVar, ""); !slices.Equal(got, tc.fixed) {
				t.Errorf("unset command = %v, want %v", got, tc.fixed)
			}
			want := append(slices.Clone(tc.fixed), extra...)
			if got := commandTokens(t, tc.file, tc.svc, tc.envVar, strings.Join(extra, " ")); !slices.Equal(got, want) {
				t.Errorf("set command = %v, want %v", got, want)
			}
		})
	}
}

// TestEveryExtraArgsServiceTemplateConsumesTheVariable pins that each service
// that honors extra_args has a template (and CPU variant) that actually reads
// its variable, and that no other embedded template reads one.
func TestEveryExtraArgsServiceTemplateConsumesTheVariable(t *testing.T) {
	for _, svc := range ExtraArgsServices() {
		if !ComposeConsumesExtraArgs(ServiceMap[svc], svc) {
			t.Errorf("ServiceMap[%q] does not reference its extra-args variable", svc)
		}
	}
	raw, err := os.ReadFile(filepath.Join("compose", "llamacpp.darwin.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !ComposeConsumesExtraArgs(string(raw), "llamacpp") {
		t.Error("llamacpp CPU variant does not reference its extra-args variable")
	}
	for name, content := range ServiceMap {
		if _, ok := ExtraArgsEnvVarName(name); ok {
			continue
		}
		if strings.Contains(content, "_EXTRA_ARGS") {
			t.Errorf("%s template references an extra-args variable but does not honor extra_args", name)
		}
	}
	if ComposeConsumesExtraArgs("command: --host 0.0.0.0", "llamacpp") {
		t.Error("a template without the variable must not count as consuming it")
	}
}

// TestComposeConsumesExtraArgsMatchesCommandInterpolation pins #2218: the
// check must look at the service's command: interpolation, not at any
// substring of the file -- a comment (or any other mention) that quotes the
// variable name must NOT count as consuming it.
func TestComposeConsumesExtraArgsMatchesCommandInterpolation(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    bool
	}{
		{
			name:    "folded command interpolates it",
			content: "services:\n  llamacpp:\n    command: >-\n      --host 0.0.0.0\n      ${CITADEL_LLAMACPP_EXTRA_ARGS:-}\n",
			want:    true,
		},
		{
			// In a YAML flow sequence the interpolation must be quoted; an
			// unquoted ${...} is not valid YAML ({ opens a flow mapping).
			name:    "exec-form command interpolates it",
			content: "services:\n  llamacpp:\n    command: [--host, 0.0.0.0, \"${CITADEL_LLAMACPP_EXTRA_ARGS}\"]\n",
			want:    true,
		},
		{
			name:    "a comment mentioning the variable is not consumption",
			content: "# ${CITADEL_LLAMACPP_EXTRA_ARGS:-} is injected by citadel\nservices:\n  llamacpp:\n    command: --host 0.0.0.0\n",
			want:    false,
		},
		{
			name:    "an environment mention is not consumption",
			content: "services:\n  llamacpp:\n    environment:\n      FOO: ${CITADEL_LLAMACPP_EXTRA_ARGS}\n    command: --host 0.0.0.0\n",
			want:    false,
		},
		{
			name:    "a mention under another service is not consumption",
			content: "services:\n  vllm:\n    command: ${CITADEL_LLAMACPP_EXTRA_ARGS}\n",
			want:    false,
		},
		{
			name:    "a longer variable name is not the extra-args one",
			content: "services:\n  llamacpp:\n    command: ${CITADEL_LLAMACPP_EXTRA_ARGS_FOO}\n",
			want:    false,
		},
		{
			name:    "no command at all",
			content: "services:\n  llamacpp:\n    image: example/llamacpp\n",
			want:    false,
		},
		{
			name:    "unparseable YAML is not consumption",
			content: "services:\n\tllamacpp:\n\t\tcommand: ${CITADEL_LLAMACPP_EXTRA_ARGS}\n",
			want:    false,
		},
		{
			// #2218: compose's `$$` is the escape for a literal dollar sign, so
			// an escaped reference is not an interpolation.
			name:    "an escaped bare reference ($$NAME) is a literal",
			content: "services:\n  llamacpp:\n    command: --host 0.0.0.0 $$CITADEL_LLAMACPP_EXTRA_ARGS\n",
			want:    false,
		},
		{
			name:    "an escaped braced reference ($${NAME:-}) is a literal",
			content: "services:\n  llamacpp:\n    command: --host 0.0.0.0 $${CITADEL_LLAMACPP_EXTRA_ARGS:-}\n",
			want:    false,
		},
		{
			name:    "an unclosed ${NAME is not interpolation",
			content: "services:\n  llamacpp:\n    command: --host 0.0.0.0 ${CITADEL_LLAMACPP_EXTRA_ARGS\n",
			want:    false,
		},
		{
			name:    "a bare $NAME interpolation counts",
			content: "services:\n  llamacpp:\n    command: --host 0.0.0.0 $CITADEL_LLAMACPP_EXTRA_ARGS\n",
			want:    true,
		},
		{
			name:    "a ${NAME:-} interpolation counts",
			content: "services:\n  llamacpp:\n    command: --host 0.0.0.0 ${CITADEL_LLAMACPP_EXTRA_ARGS:-}\n",
			want:    true,
		},
	}
	for _, tc := range cases {
		if got := ComposeConsumesExtraArgs(tc.content, "llamacpp"); got != tc.want {
			t.Errorf("%s: ComposeConsumesExtraArgs = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestValidateExtraArgsAcceptedValuesAreNotFlags pins #2218: no value the
// allowlist accepts may start with "-" -- except -1 after a GPU-layer flag,
// the one documented exception (-ngl -1 means "auto"). A value shaped like a
// flag would be parsed as another flag by llama-server (or by the bonsai
// fork, which may not even know the flag), silently changing behaviour
// instead of being refused.
func TestValidateExtraArgsAcceptedValuesAreNotFlags(t *testing.T) {
	// #2218 (review): every dash-prefixed candidate value must be refused for
	// every non-switch allowlisted flag, with exactly one exception: -1 after
	// a GPU-layer flag (-ngl -1 means "auto" in llama.cpp).
	candidates := []string{
		"-1", "-2", "-0", "-", "--host", "--jinja", "-a", "-on",
		"-auto", "-f16", "-/models/draft.gguf", "-a=CPU", "--host=CPU", "draft,-x",
	}
	for flag, spec := range extraArgAllowlist {
		if spec.kind == kindSwitch {
			if _, err := ValidateExtraArgs("llamacpp", []string{flag}); err != nil {
				t.Errorf("%s alone must be accepted: %v", flag, err)
			}
			continue
		}
		for _, v := range candidates {
			_, err := ValidateExtraArgs("llamacpp", []string{flag, v})
			if spec.kind == kindGPULayer && v == "-1" {
				if err != nil {
					t.Errorf("%s -1 must be accepted: %v", flag, err)
				}
				continue
			}
			if err == nil {
				t.Errorf("flag %s accepted dash-prefixed value %q; only -1 after a GPU-layer flag may start with -", flag, v)
			}
		}
	}
	// No enum value may itself be flag-shaped.
	for flag, spec := range extraArgAllowlist {
		for _, e := range spec.enum {
			if strings.HasPrefix(e, "-") {
				t.Errorf("enum value %q for %s starts with -", e, flag)
			}
		}
	}
}
