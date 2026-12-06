package cmd

import (
	"os"
	"path/filepath"
	"testing"
)

// A swap's SERVICE_START carries the persisted GGUF selection for llamacpp and
// bonsai, never the inference request's model string (aceteam-ai/citadel-cli#2201).
func TestSwapStartModelUsesPersistedGGUFSelection(t *testing.T) {
	cfg := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cfg, "services"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "services", "llamacpp.env"), []byte("LLAMACPP_MODEL=M-Q4_K_M-00001-of-00002.gguf\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := swapStartModel(cfg, "llamacpp", "q4_k_m"); got != "M-Q4_K_M-00001-of-00002.gguf" {
		t.Errorf("llamacpp = %q, want the persisted file", got)
	}
	// Nothing persisted: no model rather than the request string.
	if got := swapStartModel(cfg, "bonsai", "bonsai-27b"); got != "" {
		t.Errorf("bonsai without a persisted file = %q, want empty", got)
	}
	// Other engines keep the requested model.
	if got := swapStartModel(cfg, "vllm", "org/model"); got != "org/model" {
		t.Errorf("vllm = %q", got)
	}
}
