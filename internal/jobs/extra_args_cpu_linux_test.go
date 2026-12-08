//go:build linux

package jobs

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/services"
)

// TestRequireComposeConsumesExtraArgs_UnknownGPUKeepsCPUVariant pins
// aceteam-ai/citadel-cli#2218 item 6: with unknown GPU evidence the start path
// must not tell an operator that an unedited old CPU-variant template is a
// "hand-edited compose file". The stale CPU variant is a known historical
// template of the SAME flavor as the file on disk, so it is upgraded in place.
func TestRequireComposeConsumesExtraArgs_UnknownGPUKeepsCPUVariant(t *testing.T) {
	t.Setenv("CITADEL_NODE_DIR", "")
	dir := t.TempDir()
	servicesDir := filepath.Join(dir, "services")
	if err := os.MkdirAll(servicesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(servicesDir, "llamacpp.yml")

	// The pre-#2200 CPU variant citadel itself wrote: the current CPU template
	// with the extra-args line dropped, registered as a known historical hash.
	cpu, err := os.ReadFile(filepath.Join("..", "..", "services", "compose", "llamacpp.darwin.yml"))
	if err != nil {
		t.Fatal(err)
	}
	old := strings.Replace(string(cpu), "      ${"+services.EnvLlamacppExtraArgs+":-}\n", "", 1)
	if old == string(cpu) {
		t.Fatal("test fixture did not remove the extra-args line")
	}
	sum := sha256.Sum256([]byte(old))
	oldHash := hex.EncodeToString(sum[:])
	services.KnownComposeHashes["llamacpp"][oldHash] = true
	t.Cleanup(func() { delete(services.KnownComposeHashes["llamacpp"], oldHash) })
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}

	// Unknown GPU evidence (negative count): SelectComposeForHost preserves the
	// existing flavor and hands back the CUDA template.
	h := &ServiceHandler{ConfigDir: dir, gpuCount: func() int { return -1 }}
	if err := h.requireComposeConsumesExtraArgs("llamacpp", path); err != nil {
		t.Fatalf("stale unedited CPU variant must be refreshed, got: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(cpu) {
		t.Fatal("the stale CPU variant was not upgraded to the current CPU template")
	}
	if !services.ComposeConsumesExtraArgs(string(got), "llamacpp") {
		t.Fatal("the refreshed CPU template does not consume the extra-args variable")
	}

	// A genuinely hand-edited CPU variant (unknown hash) is still refused.
	edited := old + "# operator edit\n"
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.requireComposeConsumesExtraArgs("llamacpp", path); err == nil {
		t.Fatal("a hand-edited CPU variant must be refused")
	}
	if got, _ := os.ReadFile(path); string(got) != edited {
		t.Fatal("a hand-edited CPU variant was modified")
	}
}
