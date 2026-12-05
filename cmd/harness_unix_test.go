//go:build !windows

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/agentsprobe"
	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
)

// End to end through the real hardened probe, with fake binaries in a temp dir
// as the whole PATH: an installed tested version, an installed untested one,
// and a missing binary are all reported without error.
func TestHarnessListWithFakeBinaryFixture(t *testing.T) {
	dir := t.TempDir()
	for name, out := range map[string]string{"opencode": "opencode 1.19.6", "qwen": "qwen 0.0.1"} {
		script := "#!/bin/sh\necho '" + out + "'\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	d := harnessListDeps{
		registry: harnessregistry.Default,
		uid:      func() int { return 1000 },
		resolve:  func() (agentsprobe.Target, error) { t.Error("resolved for non-root"); return agentsprobe.Target{}, nil },
		probe:    agentsprobe.ProbeBinary,
	}
	out := runHarnessList(t, d, "--json")
	for _, want := range []string{`"installed_version": "1.19.6"`, `"version_status": "tested"`, `"version_status": "untested"`, `"version_status": "not_installed"`} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}
