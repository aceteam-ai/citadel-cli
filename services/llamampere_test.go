package services

import (
	"slices"
	"strings"
	"testing"
)

func TestLlamAmpereExtraArgs(t *testing.T) {
	accepted := [][]string{
		{"--ple", "/models/qwen4_ple_q8_0.gguf"},
		{"--ple", "/models/a.gguf,/models/sub/b.gguf"},
		{"--preset", "24dense"},
		{"--preset", "16qwen4-headless"},
		{"--spec-type", "draft-dflash"},
		{"-md", "/models/draft.gguf"},
		{"--moe-ram-mib", "off"},
		{"--moe-ram-mib", "32768"},
		{"--moe-cache", "soft"},
		{"--moe-cache", "4096"},
		{"-c", "100000", "-ngl", "99"}, // the shared llama-server flags still apply
	}
	for _, args := range accepted {
		if _, err := ValidateExtraArgs("llamampere", args); err != nil {
			t.Errorf("%v refused: %v", args, err)
		}
	}
	refused := [][]string{
		{"--ple", "/etc/passwd"},
		{"--ple", "/models/a.gguf,/etc/passwd"},
		{"--ple", "/models/a.gguf,"},
		{"--ple", "/models/../etc/x.gguf"},
		{"--ple", "a.gguf"},
		{"--preset", "99dense"},
		{"--preset"},
		{"--moe-ram-mib", "lots"},
		{"--moe-cache", "-1"},
		{"-md", "/tmp/draft.gguf"},
		{"--host", "0.0.0.0"},
		{"--port", "1"},
		{"--api-key", "k"},
		{"-hf", "org/repo"},
		{"--model-url", "https://example.com/x.gguf"},
		{"--spec-draft-hf", "org/repo"},
		{"--cache-disk-path", "/models/c"},
		{"--log-file", "/models/log"},
	}
	for _, args := range refused {
		if _, err := ValidateExtraArgs("llamampere", args); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
	// Stock llama-server exits on an unknown flag, so the additions stay out.
	for flag, value := range map[string]string{"--ple": "/models/a.gguf", "--preset": "auto", "--moe-ram-mib": "1", "--moe-cache": "on"} {
		for _, svc := range []string{"llamacpp", "bonsai"} {
			if _, err := ValidateExtraArgs(svc, []string{flag, value}); err == nil {
				t.Errorf("%s accepted the llamampere-only flag %s", svc, flag)
			}
		}
	}
}

func TestLlamAmpereComputeCapGate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		caps    []string
		fit     ComputeCapFit
		refused bool
	}{
		{"ampere", []string{"8.6"}, ComputeCapOK, false},
		{"two ampere", []string{"8.6", "8.6"}, ComputeCapOK, false},
		{"unknown", nil, ComputeCapUnknown, false},
		{"a100", []string{"8.0"}, ComputeCapUnsupported, true},
		{"ada", []string{"8.9"}, ComputeCapUnsupported, true},
		{"mixed", []string{"8.6", "9.0"}, ComputeCapUnsupported, true},
		{"one unreadable", []string{"8.6", "[N/A]"}, ComputeCapUnknown, false},
		{"unreadable and ada", []string{"[N/A]", "8.9"}, ComputeCapUnsupported, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caps := func() []string { return tc.caps }
			if got := ComputeCapFitFor("llamampere", caps); got != tc.fit {
				t.Errorf("fit = %v, want %v", got, tc.fit)
			}
			if got := ComputeCapStartRefusal("llamampere", caps); (got != "") != tc.refused {
				t.Errorf("start refusal = %q, want refused=%v", got, tc.refused)
			}
			got := FilterByComputeCap([]string{"llamacpp", "llamampere", "vllm"}, caps)
			if slices.Contains(got, "llamampere") != (tc.fit == ComputeCapOK) {
				t.Errorf("advertised = %v", got)
			}
			if !slices.Contains(got, "llamacpp") || !slices.Contains(got, "vllm") {
				t.Errorf("an ungated engine was dropped: %v", got)
			}
		})
	}
	never := func() []string { t.Fatal("ungated engine probed the GPU"); return nil }
	FilterByComputeCap([]string{"llamacpp", "bonsai"}, never)
	if ComputeCapStartRefusal("llamacpp", never) != "" {
		t.Error("llamacpp refused")
	}
}

// The prompt cache must stay in memory, and one download must serve both
// engines.
func TestLlamAmpereComposeKeepsPromptsOffDiskAndSharesTheStore(t *testing.T) {
	c := ServiceMap["llamampere"]
	if !strings.Contains(c, "\n      --no-cache-disk\n") {
		t.Error("the prompt-cache disk tier is not disabled")
	}
	if EngineCacheDirs["llamampere"] != EngineCacheDirs["llamacpp"] {
		t.Error("llamampere and llamacpp must share one GGUF directory")
	}
}
