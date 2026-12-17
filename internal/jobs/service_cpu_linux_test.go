//go:build linux

package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/clilog"
	"github.com/aceteam-ai/citadel-cli/internal/compose"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	embeddedservices "github.com/aceteam-ai/citadel-cli/services"
)

// captureJobsJournalStderr runs fn with stderr captured, the stream the
// systemd worker unit records in the journal.
func captureJobsJournalStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	realStderr := os.Stderr
	os.Stderr = w
	captured := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(r)
		captured <- string(data)
	}()
	fn()
	os.Stderr = realStderr
	_ = w.Close()
	return <-captured
}

// #1545: the worker SERVICE_START and APPLY_DEVICE_CONFIG start paths both
// materialize through ensureEmbeddedComposeFile, which must hand a
// journal-visible logger to compose.ReconcileCPUComposeOnDisk so a GPU/CPU
// template switch is never silent in the worker journal.
func TestServiceStartPathsJournalEveryHostTemplateSwitch(t *testing.T) {
	t.Setenv("CITADEL_NODE_DIR", "")
	home := t.TempDir()
	restore, err := platform.OverrideHomeDirectoryForTesting(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = clilog.Close() // reopen lazily against the restored home
		if err := restore(); err != nil {
			t.Error(err)
		}
	})
	if err := clilog.Close(); err != nil {
		t.Fatal(err)
	}

	type startPath struct {
		name  string
		start func(dir string, gpuCount func() int) error
	}
	paths := []startPath{
		{"SERVICE_START", func(dir string, gpuCount func() int) error {
			h := NewServiceHandler(dir)
			h.gpuCount = gpuCount
			svc := manifestService{Name: "ollama", Type: "docker", ComposeFile: "services/ollama.yml"}
			return h.prepareEmbeddedComposeForStart(svc)
		}},
		{"APPLY_DEVICE_CONFIG", func(dir string, gpuCount func() int) error {
			ch := NewConfigHandler(dir)
			ch.gpuCount = gpuCount
			return ch.materializeServiceCompose(dir, "ollama")
		}},
	}
	for _, path := range paths {
		t.Run(path.name, func(t *testing.T) {
			dir := t.TempDir()
			// Fresh GPU materialization is not a switch: nothing to journal yet.
			if err := path.start(dir, func() int { return 1 }); err != nil {
				t.Fatal(err)
			}
			cpu := captureJobsJournalStderr(t, func() {
				if err := path.start(dir, func() int { return 0 }); err != nil {
					t.Fatal(err)
				}
			})
			if !strings.Contains(cpu, "compose: ollama switched to CPU host template") {
				t.Fatalf("%s GPU -> CPU switch is not journal-visible on stderr:\n%s", path.name, cpu)
			}
			gpu := captureJobsJournalStderr(t, func() {
				if err := path.start(dir, func() int { return 1 }); err != nil {
					t.Fatal(err)
				}
			})
			if !strings.Contains(gpu, "compose: ollama switched to NVIDIA host template") {
				t.Fatalf("%s CPU -> GPU switch is not journal-visible on stderr:\n%s", path.name, gpu)
			}
		})
	}
}

func TestEmbeddedComposeTracksCPUAndGPUWithoutTouchingOtherEngines(t *testing.T) {
	for _, name := range []string{"ollama", "llamacpp"} {
		for _, namespaced := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "/default", true: "/override"}[namespaced], func(t *testing.T) {
				dir := t.TempDir()
				override := ""
				if namespaced {
					override = dir
				}
				t.Setenv("CITADEL_NODE_DIR", override)
				cpu, err := os.ReadFile(filepath.Join("..", "..", "services", "compose", name+".darwin.yml"))
				if err != nil {
					t.Fatal(err)
				}
				count, probes := 0, 0
				h := NewServiceHandler(dir)
				h.gpuCount = func() int { probes++; return count }
				for _, gpuCount := range []int{0, 1, 0} {
					count = gpuCount
					if err := h.ensureEmbeddedComposeFile(name); err != nil {
						t.Fatal(err)
					}
					want := string(cpu)
					if count > 0 {
						want = embeddedservices.ServiceMap[name]
					}
					want, _, err = compose.EnsureNamespacedContainerName(want, name, override)
					if err != nil {
						t.Fatal(err)
					}
					path := filepath.Join(dir, "services", name+".yml")
					got, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					if string(got) != want {
						t.Fatalf("%s with GPU count %d did not materialize the selected template", name, count)
					}
					info, err := os.Stat(path)
					if err != nil || info.Mode().Perm() != 0600 {
						t.Fatalf("compose permissions: %v, %v", info, err)
					}
				}
				if probes != 3 {
					t.Fatalf("GPU policy was not resolved at each start: got %d probes", probes)
				}
			})
		}
	}

	for _, name := range []string{"vllm", "sglang"} {
		t.Run(name+"/unchanged", func(t *testing.T) {
			t.Setenv("CITADEL_NODE_DIR", "")
			dir := t.TempDir()
			h := NewServiceHandler(dir)
			h.gpuCount = func() int { t.Fatal("CUDA-only engine must not use the CPU fallback"); return 0 }
			if err := h.ensureEmbeddedComposeFile(name); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(filepath.Join(dir, "services", name+".yml"))
			if err != nil || string(got) != embeddedservices.ServiceMap[name] {
				t.Fatalf("changed CUDA-only template: %v", err)
			}
		})
	}
}

func TestExistingManifestComposeUsesHostSelectionAtEveryStart(t *testing.T) {
	for _, name := range []string{"ollama", "llamacpp"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("CITADEL_NODE_DIR", "")
			dir := t.TempDir()
			h := NewServiceHandler(dir)
			count := 1
			h.gpuCount = func() int { return count }
			svc := manifestService{Name: name, Type: "docker", ComposeFile: "services/" + name + ".yml"}
			if err := h.prepareEmbeddedComposeForStart(svc); err != nil {
				t.Fatal(err)
			}
			count = 0
			if err := h.prepareEmbeddedComposeForStart(svc); err != nil {
				t.Fatal(err)
			}
			want, _ := embeddedservices.ComposeForHost(name, "linux", func() int { return 0 })
			got, err := os.ReadFile(filepath.Join(dir, svc.ComposeFile))
			if err != nil || string(got) != want {
				t.Fatalf("existing manifest kept GPU template: %v", err)
			}
			custom := filepath.Join(dir, "custom.yml")
			original := embeddedservices.ServiceMap[name]
			if err := os.WriteFile(custom, []byte(original), 0600); err != nil {
				t.Fatal(err)
			}
			h.gpuCount = func() int { t.Fatal("custom compose probed GPU"); return 0 }
			svc.ComposeFile = "custom.yml"
			if err := h.prepareEmbeddedComposeForStart(svc); err != nil {
				t.Fatal(err)
			}
			got, err = os.ReadFile(custom)
			if err != nil || string(got) != original {
				t.Fatalf("custom compose changed: %v", err)
			}
		})
	}
}

// A manifest-listed build-based service whose canonical compose file is
// already on disk must get its build context on the worker SERVICE_START job
// path, which prepareEmbeddedComposeForStart also covers for the
// reservation-release restart. unlimited-ocr is CUDA-only (no CPU variant), so
// the template is never reconciled here, but the Dockerfile is still required
// before the compose up.
func TestServiceStartJobMaterializesBuildContextForExistingCompose(t *testing.T) {
	t.Setenv("CITADEL_NODE_DIR", "")
	t.Setenv("CITADEL_CONTAINER_RUNTIME", "docker")
	dir := t.TempDir()
	manifest := "services:\n  - name: unlimited-ocr\n    type: docker\n    compose_file: services/unlimited-ocr.yml\n"
	if err := os.WriteFile(filepath.Join(dir, "citadel.yaml"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	composePath := filepath.Join(dir, "services", "unlimited-ocr.yml")
	if err := os.MkdirAll(filepath.Dir(composePath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(composePath, []byte(embeddedservices.ServiceMap["unlimited-ocr"]), 0600); err != nil {
		t.Fatal(err)
	}
	dockerfile := filepath.Join(dir, "services", "unlimited-ocr", "Dockerfile")
	if _, err := os.Stat(dockerfile); !os.IsNotExist(err) {
		t.Fatalf("precondition: Dockerfile should be absent, stat err=%v", err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\nexit 37\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	h := NewServiceHandler(dir)
	// CUDA-only admission needs GPU evidence; the fake engine then fails the
	// compose up, but the build context must already be on disk.
	h.gpuCount = func() int { return 1 }
	h.dockerServiceRunningFn = func(string) bool { return false }
	h.externalEngineServingFn = func(context.Context, string, int) ([]string, bool) { return nil, false }
	out, err := h.Execute(testCtx(), &nexus.Job{ID: "aux-files", Type: "SERVICE_START", Payload: map[string]string{"service": "unlimited-ocr"}})
	if err != nil {
		t.Fatal(err)
	}
	var result serviceResult
	if jsonErr := json.Unmarshal(out, &result); jsonErr != nil || result.Error == "" {
		t.Fatalf("fake engine did not refuse the compose up: %s", out)
	}
	got, err := os.ReadFile(dockerfile)
	if err != nil {
		t.Fatalf("SERVICE_START did not materialize the build context: %v", err)
	}
	if string(got) != embeddedservices.UnlimitedOCRDockerfile {
		t.Fatal("materialized Dockerfile differs from the embedded one")
	}
}

// An already-running service still reaches materialization through Execute.
// Runtime and serving probes are fakes; PATH contains no host commands.
func TestServiceStartExistingManifestReconcilesBeforeRunningShortcut(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv("CITADEL_NODE_DIR", "")
	for _, name := range []string{"ollama", "llamacpp"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			h := NewServiceHandler(dir)
			count := 1
			probes := 0
			h.gpuCount = func() int { probes++; return count }
			h.dockerServiceRunningFn = func(string) bool { return true }
			h.externalEngineServingFn = func(context.Context, string, int) ([]string, bool) {
				t.Fatal("external engine probe reached")
				return nil, false
			}
			manifest := fmt.Sprintf("services:\n  - name: %s\n    type: docker\n    compose_file: services/%s.yml\n", name, name)
			if err := os.WriteFile(filepath.Join(dir, "citadel.yaml"), []byte(manifest), 0600); err != nil {
				t.Fatal(err)
			}
			if err := h.ensureEmbeddedComposeFile(name); err != nil {
				t.Fatal(err)
			}
			probes = 0
			for _, n := range []int{0, 1, 0} {
				count = n
				_, err := h.Execute(testCtx(), &nexus.Job{ID: "cpu-start-fixture", Type: "SERVICE_START", Payload: map[string]string{"service": name}})
				if err != nil {
					t.Fatal(err)
				}
				want, _ := embeddedservices.ComposeForHost(name, "linux", func() int { return count })
				got, err := os.ReadFile(filepath.Join(dir, "services", name+".yml"))
				if err != nil || string(got) != want {
					t.Fatalf("start shortcut kept wrong variant for count %d: %v", count, err)
				}
			}
			if probes != 3 {
				t.Fatalf("existing manifest did not sample every start: %d", probes)
			}
		})
	}
}
