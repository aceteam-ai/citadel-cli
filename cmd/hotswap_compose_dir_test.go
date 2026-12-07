package cmd

import "testing"

// newModelSwapManager must hand the node config dir to the swap manager so the
// image preflight and pull read the same compose files the start runs.
func TestNewModelSwapManagerWiresComposeDir_Lane2242(t *testing.T) {
	t.Setenv("CITADEL_MODEL_HOTSWAP", "1")
	dir := writeManifestWithServices(t, []Service{{
		Name:        "llamacpp",
		Type:        "docker",
		ComposeFile: "services/llamacpp.yml",
	}})

	m := newModelSwapManager(dir, t.TempDir(), nil, nil)
	if m == nil {
		t.Fatal("newModelSwapManager returned nil with hotswap enabled and a config dir")
	}
	if got := m.ComposeDir(); got != dir {
		t.Errorf("ComposeDir = %q, want the node config dir %q", got, dir)
	}
}
