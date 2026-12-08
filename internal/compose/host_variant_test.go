package compose

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/composerefresh"
	"github.com/aceteam-ai/citadel-cli/services"
)

func TestCPUComposeReconcileTracksBothDirectionsAndStamp(t *testing.T) {
	for _, name := range []string{"ollama", "llamacpp"} {
		for _, namespaced := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/namespaced=%v", name, namespaced), func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, name+".yml")
				override := ""
				if namespaced {
					override = dir
				}
				cpu, _ := services.ComposeForHost(name, "linux", func() int { return 0 })
				gpu, err := os.ReadFile(filepath.Join("..", "..", "services", "compose", name+".yml"))
				if err != nil {
					t.Fatal(err)
				}
				current, _, err := EnsureNamespacedContainerName(string(gpu), name, override)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(current), 0600); err != nil {
					t.Fatal(err)
				}
				stampPath := filepath.Join(dir, composerefresh.StampFileName)
				stamp := map[string]any{"version": "same-version", "hashes": map[string]string{name: fmt.Sprintf("%x", sha256.Sum256([]byte(current))), "vllm": "untouched"}}
				b, _ := json.Marshal(stamp)
				if err := os.WriteFile(stampPath, b, 0600); err != nil {
					t.Fatal(err)
				}
				for _, selected := range []string{cpu, string(gpu), cpu} {
					// The logger is part of the caller contract (#1545); this
					// file-only fixture exercises the tolerated nil (no line
					// recorded).
					changed, err := ReconcileCPUComposeOnDisk(path, name, selected, override, nil)
					if err != nil || !changed {
						t.Fatalf("transition: %v %v", changed, err)
					}
					want, _, _ := EnsureNamespacedContainerName(selected, name, override)
					got, err := os.ReadFile(path)
					if err != nil || string(got) != want {
						t.Fatalf("wrong selected content: %v", err)
					}
					info, err := os.Stat(path)
					if err != nil || info.Mode().Perm() != 0600 {
						t.Fatalf("permissions: %v %v", info, err)
					}
					var recorded struct {
						Version string            `json:"version"`
						Hashes  map[string]string `json:"hashes"`
					}
					b, err := os.ReadFile(stampPath)
					if err != nil {
						t.Fatal(err)
					}
					if err := json.Unmarshal(b, &recorded); err != nil {
						t.Fatal(err)
					}
					if recorded.Version != "same-version" || recorded.Hashes["vllm"] != "untouched" || recorded.Hashes[name] != fmt.Sprintf("%x", sha256.Sum256(got)) {
						t.Fatalf("stamp drift: %+v", recorded)
					}
					fixedTime := time.Unix(100, 0)
					if err := os.Chtimes(path, fixedTime, fixedTime); err != nil {
						t.Fatal(err)
					}
					changed, err = ReconcileCPUComposeOnDisk(path, name, selected, override, nil)
					if err != nil || changed {
						t.Fatalf("repeat rewrote: %v %v", changed, err)
					}
					info, _ = os.Stat(path)
					if !info.ModTime().Equal(fixedTime) {
						t.Fatal("idempotent call rewrote file")
					}
				}
			})
		}
	}
}

func TestCPUComposeReconcilePreservesEditsAndForeignNamespaces(t *testing.T) {
	gpu, err := os.ReadFile(filepath.Join("..", "..", "services", "compose", "ollama.yml"))
	if err != nil {
		t.Fatal(err)
	}
	cpu, _ := services.ComposeForHost("ollama", "linux", func() int { return 0 })
	for _, fixture := range []string{string(gpu) + "\n# operator change\n", rewriteHostVariantNameForTest(t, string(gpu), "ollama", "/foreign"), "services: {}\n"} {
		dir := t.TempDir()
		path := filepath.Join(dir, "ollama.yml")
		if err := os.WriteFile(path, []byte(fixture), 0600); err != nil {
			t.Fatal(err)
		}
		changed, err := ReconcileCPUComposeOnDisk(path, "ollama", cpu, dir, nil)
		if err != nil || changed {
			t.Fatalf("edited/foreign file changed: %v %v", changed, err)
		}
		got, _ := os.ReadFile(path)
		if string(got) != fixture {
			t.Fatal("operator content lost")
		}
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "operator.yml")
	path := filepath.Join(dir, "ollama.yml")
	if err := os.WriteFile(target, gpu, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, err := ReconcileCPUComposeOnDisk(path, "ollama", cpu, "", nil); err == nil {
		t.Fatal("symlink accepted")
	}
	got, _ := os.ReadFile(target)
	if string(got) != string(gpu) {
		t.Fatal("symlink target changed")
	}
}

func rewriteHostVariantNameForTest(t *testing.T, content, name, override string) string {
	t.Helper()
	got, _, err := EnsureNamespacedContainerName(content, name, override)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestCPUFlavorFlipIsLoggedExactlyWhenChanged(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ollama.yml")
	if err := os.WriteFile(path, []byte(services.ServiceMap["ollama"]), 0600); err != nil {
		t.Fatal(err)
	}
	cpu, _ := services.ComposeForHost("ollama", "linux", func() int { return 0 })
	calls := 0
	log := func(format string, args ...any) {
		calls++
		if !strings.Contains(fmt.Sprintf(format, args...), "ollama switched to CPU") {
			t.Fatal("missing flip evidence")
		}
	}
	if changed, err := ReconcileCPUComposeOnDisk(path, "ollama", cpu, "", log); err != nil || !changed || calls != 1 {
		t.Fatal("flip was not logged", err, calls)
	}
	if changed, err := ReconcileCPUComposeOnDisk(path, "ollama", cpu, "", log); err != nil || changed || calls != 1 {
		t.Fatal("unchanged flavor logged again", err, calls)
	}
}

func TestRefreshStaleKnownCompose(t *testing.T) {
	current := services.ServiceMap["llamacpp"]
	old := strings.Replace(current, "      ${"+services.EnvLlamacppExtraArgs+":-}\n", "", 1)
	if old == current {
		t.Fatal("fixture did not produce an older template")
	}
	sum := sha256.Sum256([]byte(old))
	hash := hex.EncodeToString(sum[:])
	services.KnownComposeHashes["llamacpp"][hash] = true
	t.Cleanup(func() { delete(services.KnownComposeHashes["llamacpp"], hash) })

	write := func(content string) string {
		path := filepath.Join(t.TempDir(), "llamacpp.yml")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	read := func(path string) string {
		data, _ := os.ReadFile(path)
		return string(data)
	}

	// Known older template, same flavor: replaced.
	path := write(old)
	changed, err := RefreshStaleKnownCompose(path, "llamacpp", current, "")
	if err != nil || !changed || read(path) != current {
		t.Fatalf("known stale template not refreshed: changed=%v err=%v", changed, err)
	}
	// Already current: untouched.
	if changed, err := RefreshStaleKnownCompose(path, "llamacpp", current, ""); err != nil || changed {
		t.Fatalf("current template touched: %v %v", changed, err)
	}
	// Operator edit (unknown hash): untouched.
	edited := old + "# edit\n"
	path = write(edited)
	if changed, err := RefreshStaleKnownCompose(path, "llamacpp", current, ""); err != nil || changed || read(path) != edited {
		t.Fatalf("hand-edited template touched: %v %v", changed, err)
	}
	// Different GPU flavor: left to ReconcileCPUComposeOnDisk.
	path = write(old)
	cpuBytes, err := os.ReadFile(filepath.Join("..", "..", "services", "compose", "llamacpp.darwin.yml"))
	if err != nil {
		t.Fatal(err)
	}
	cpu := string(cpuBytes)
	if services.ComposeDeclaresNvidiaReservation(cpu) == services.ComposeDeclaresNvidiaReservation(old) {
		t.Fatal("fixture could not change the GPU flavor")
	}
	if changed, err := RefreshStaleKnownCompose(path, "llamacpp", cpu, ""); err != nil || changed || read(path) != old {
		t.Fatalf("flavor change was not left alone: %v %v", changed, err)
	}
	// Missing file: nothing to do.
	if changed, err := RefreshStaleKnownCompose(filepath.Join(t.TempDir(), "none.yml"), "llamacpp", current, ""); err != nil || changed {
		t.Fatalf("missing file: %v %v", changed, err)
	}
}
