//go:build linux

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/composerefresh"
	"github.com/aceteam-ai/citadel-cli/services"
)

// #1545: every start path must journal a GPU/CPU template switch. The
// boot/module/control-center start reconciles through
// reconcileHostComposeForStart and `citadel run` through ensureComposeFile;
// both funnel into ensureComposeFileForHost, which must hand the CLI logger
// to compose.ReconcileCPUComposeOnDisk so the switch is never silent.
func TestStartPathsLogEveryHostTemplateSwitch(t *testing.T) {
	t.Setenv("CITADEL_NODE_DIR", "")
	home := t.TempDir()
	useCmdFixtureHome(t, home)
	logPath := filepath.Join(home, ".citadel-cli", "logs", "citadel-"+time.Now().Format("2006-01-02")+".log")
	dir := t.TempDir()
	// Fresh GPU materialization is not a switch: nothing to journal yet.
	if err := ensureComposeFileForHost(dir, "ollama", "linux", func() int { return 1 }); err != nil {
		t.Fatal(err)
	}
	// Boot/module/control-center start path: GPU -> CPU must be logged.
	path := filepath.Join(dir, "services", "ollama.yml")
	if err := reconcileHostComposeForStart("ollama", path, func() int { return 0 }); err != nil {
		t.Fatal(err)
	}
	// `citadel run` start path: CPU -> GPU must be logged.
	if err := ensureComposeFileForHost(dir, "ollama", "linux", func() int { return 1 }); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("start paths did not journal the switches: %v", err)
	}
	for _, want := range []string{
		"compose: ollama switched to CPU host template",
		"compose: ollama switched to NVIDIA host template",
	} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("journal is missing %q:\n%s", want, data)
		}
	}
}

// These cmd tests are for CI; local verification does not execute the cmd suite.
func TestEnsureComposeFileSelectsHostVariantOnRepeatedCalls(t *testing.T) {
	t.Setenv("CITADEL_NODE_DIR", "")
	for _, name := range []string{"ollama", "llamacpp"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			count := 0
			probe := func() int { return count }
			for _, n := range []int{0, 1, 0} {
				count = n
				if err := ensureComposeFileForHost(dir, name, "linux", probe); err != nil {
					t.Fatal(err)
				}
				want, _ := services.ComposeForHost(name, "linux", probe)
				got, err := os.ReadFile(filepath.Join(dir, "services", name+".yml"))
				if err != nil || string(got) != want {
					t.Fatalf("wrong host variant: %v", err)
				}
			}
		})
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "services"), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "services", "custom.yml")
	if err := os.WriteFile(path, []byte("custom compose"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ensureComposeFileForHost(dir, "custom", "linux", func() int { t.Fatal("custom compose probed GPU"); return 0 }); err != nil {
		t.Fatal(err)
	}
}

func TestManifestStartReconcilesCPUVariantWithoutCreatingCustomFiles(t *testing.T) {
	t.Setenv("CITADEL_NODE_DIR", "")
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "services"), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "services", "llamacpp.yml")
	if err := os.WriteFile(path, []byte(services.ServiceMap["llamacpp"]), 0600); err != nil {
		t.Fatal(err)
	}
	if err := reconcileHostComposeForStart("llamacpp", path, func() int { return 0 }); err != nil {
		t.Fatal(err)
	}
	want, _ := services.ComposeForHost("llamacpp", "linux", func() int { return 0 })
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("manifest start kept GPU: %v", err)
	}
	if err := reconcileHostComposeForStart("llamacpp", filepath.Join(dir, "custom.yml"), func() int { t.Fatal("custom path probed GPU"); return 0 }); err != nil {
		t.Fatal(err)
	}
}

func TestBootRefreshUsesSelectedHostMap(t *testing.T) {
	dir := writeManifestWithServices(t, nil)
	t.Setenv("CITADEL_COMPOSE_NO_RECREATE_ON_UPGRADE", "1")
	called := false
	refreshManagedComposeFilesWithSweep(dir, func(opts composerefresh.Options) (composerefresh.Result, error) {
		called = true
		for _, name := range []string{"ollama", "llamacpp"} {
			want, _ := services.ComposeForHost(name, "linux", func() int { return 0 })
			if opts.Embedded[name] != want {
				t.Fatalf("boot sweep kept GPU template for %s", name)
			}
		}
		if opts.Embedded["vllm"] != services.ServiceMap["vllm"] {
			t.Fatal("CUDA-only template changed")
		}
		return composerefresh.Result{}, nil
	}, func() int { return 0 })
	if !called {
		t.Fatal("boot sweep not invoked")
	}
}

func TestUnknownGPUKeepsBothExistingFlavorsAndSkipsBootRewrite(t *testing.T) {
	t.Setenv("CITADEL_NODE_DIR", "")
	for _, name := range []string{"ollama", "llamacpp"} {
		for _, count := range []int{0, 1} {
			dir := t.TempDir()
			if err := ensureComposeFileForHost(dir, name, "linux", func() int { return count }); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "services", name+".yml")
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := ensureComposeFileForHost(dir, name, "linux", func() int { return -1 }); err != nil {
				t.Fatal(err)
			}
			if err := reconcileHostComposeForStart(name, path, func() int { return -1 }); err != nil {
				t.Fatal(err)
			}
			after, err := os.ReadFile(path)
			if err != nil || string(after) != string(before) {
				t.Fatal("unknown GPU observation changed existing flavor", err)
			}
		}
	}
	dir := writeManifestWithServices(t, nil)
	t.Setenv("CITADEL_COMPOSE_NO_RECREATE_ON_UPGRADE", "1")
	called := false
	refreshManagedComposeFilesWithSweep(dir, func(opts composerefresh.Options) (composerefresh.Result, error) {
		called = true
		for _, name := range []string{"ollama", "llamacpp"} {
			if _, ok := opts.Embedded[name]; ok {
				t.Fatal("unknown flavor was offered to sweep", name)
			}
		}
		return composerefresh.Result{}, nil
	}, func() int { return -1 })
	if !called {
		t.Fatal("sweep seam was not called")
	}
}

func TestUnknownGPUCanonicalBootStartMaterializesMissingFile(t *testing.T) {
	t.Setenv("CITADEL_NODE_DIR", "")
	for _, name := range []string{"ollama", "llamacpp"} {
		dir := t.TempDir()
		path := filepath.Join(dir, "services", name+".yml")
		if err := reconcileHostComposeForStart(name, path, func() int { return -1 }); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != services.ServiceMap[name] || !services.ComposeDeclaresNvidiaReservation(string(got)) {
			t.Fatal("missing boot compose was not materialized", name, err)
		}
	}
}

func TestUnknownGPUBootMaterializesBeforeSameVersionSweep(t *testing.T) {
	dir := writeManifestWithServices(t, nil)
	t.Setenv("CITADEL_COMPOSE_NO_RECREATE_ON_UPGRADE", "1")
	called := false
	refreshManagedComposeFilesWithSweep(dir, func(opts composerefresh.Options) (composerefresh.Result, error) {
		called = true
		for _, name := range []string{"ollama", "llamacpp"} {
			got, err := os.ReadFile(filepath.Join(dir, "services", name+".yml"))
			if err != nil || string(got) != services.ServiceMap[name] {
				t.Fatal("missing compose must exist before sweep fast path", name, err)
			}
			if _, ok := opts.Embedded[name]; ok {
				t.Fatal("uncertain existing file offered for refresh")
			}
		}
		return composerefresh.Result{Skipped: true}, nil
	}, func() int { return -1 })
	if !called {
		t.Fatal("sweep not invoked")
	}
}
