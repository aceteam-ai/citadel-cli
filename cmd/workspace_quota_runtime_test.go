//go:build linux

package cmd

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"gopkg.in/yaml.v3"
)

// Run by scripts/workspace-quota-runtime-fixture.sh, which prepares an engine
// whose volumes live on XFS with project quotas (mount) and one whose do not.
func workspaceQuotaFixture(t *testing.T) (engine, mount string) {
	t.Helper()
	engine, mount = os.Getenv("WORKSPACE_QUOTA_RUNTIME_ENGINE"), os.Getenv("WORKSPACE_QUOTA_RUNTIME_MOUNT")
	if engine == "" {
		t.Skip("opt-in runtime fixture")
	}
	return engine, mount
}

func runFixture(t *testing.T, cmd *exec.Cmd) string {
	t.Helper()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", strings.Join(cmd.Args, " "), err, out)
	}
	return string(out)
}

func freeBytes(t *testing.T, path string) uint64 {
	t.Helper()
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		t.Fatal(err)
	}
	return stat.Bavail * uint64(stat.Bsize)
}

func TestRuntimeWorkspaceQuotaCapsWrites(t *testing.T) {
	engine, mount := workspaceQuotaFixture(t)
	if mount == "" {
		t.Skip("engine without quota support")
	}
	const limit = 1 << 30
	rt := catalog.ContainerRuntime{EngineBin: engine, Bin: engine, ComposePrefix: []string{"compose"}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	dir := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(dir, "quotawriter"), "./testdata/quotawriter")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	runFixture(t, build)
	if err := os.Mkdir(filepath.Join(dir, "workspace"), 0755); err != nil {
		t.Fatal(err)
	}
	dockerfile := "FROM scratch\nCOPY quotawriter /quotawriter\nCOPY --chown=1000:1000 workspace /workspace\nUSER 1000:1000\n"
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0644); err != nil {
		t.Fatal(err)
	}
	const image = "localhost/workspace-quota-fixture:ci"
	runFixture(t, rt.EngineCommandContext(ctx, "build", "-t", image, dir))

	profile := filepath.Join(dir, "seccomp.json")
	probe := workspaceVolumeProbe(probeWorkspaceVolume)
	if err := workspaceSeccompSupport(ctx, rt); err != nil {
		// The runner's Podman is too old to start a capped workspace through
		// compose, so the node must refuse it. The rest of the test then checks
		// the cap itself through `podman run`, which reads the profile's path.
		if _, refusal := decideWorkspaceDisk(ctx, rt, limit, profile, false, probe); refusal == nil || !strings.Contains(refusal.Error(), minWorkspaceCapPodman) {
			t.Fatalf("want a refusal that names Podman %s, got %v", minWorkspaceCapPodman, refusal)
		}
		t.Log(err)
		probe = createWorkspaceProbeVolume
	}
	disk, err := decideWorkspaceDisk(ctx, rt, limit, profile, false, probe)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeWorkspaceSeccompProfile(profile); err != nil {
		t.Fatal(err)
	}
	volume, err := newWorkspaceVolumeName()
	if err != nil {
		t.Fatal(err)
	}
	before := freeBytes(t, mount)

	var out string
	if rt.IsPodman() {
		// The runner has no podman compose provider: same options, no compose.
		args := []string{"create"}
		for key, value := range workspaceVolumeOptions(rt, disk.limitBytes) {
			args = append(args, "--opt", key+"="+value)
		}
		runFixture(t, rt.Volume(ctx, append(args, volume)...))
		defer func() { _ = rt.Volume(context.Background(), "rm", "-f", volume).Run() }()
		out = runFixture(t, rt.EngineCommandContext(ctx, "run", "--rm", "--network=none", "--cap-drop=ALL", "--read-only",
			"--security-opt=no-new-privileges", "--security-opt=seccomp="+profile, "-v", volume+":/workspace",
			image, "/quotawriter", strconv.Itoa(limit)))
	} else {
		data, err := workspaceCompose(workspaceCatalogFixture(workspaceTestImage), nil, rt, volume, disk)
		if err != nil {
			t.Fatal(err)
		}
		// Only what a hosted runner lacks changes: the image, GPU and CPU count.
		var doc map[string]any
		if err := yaml.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		service := doc["services"].(map[string]any)[workspaceModuleName].(map[string]any)
		delete(service, "deploy")
		service["image"], service["cpus"], service["mem_limit"] = image, "1", "1g"
		service["command"] = []string{"/quotawriter", strconv.Itoa(limit)}
		if data, err = yaml.Marshal(doc); err != nil {
			t.Fatal(err)
		}
		compose := filepath.Join(dir, "compose.yml")
		if err := os.WriteFile(compose, data, 0600); err != nil {
			t.Fatal(err)
		}
		args := []string{"-p", "workspace-quota-fixture", "-f", compose}
		defer func() { _ = rt.ComposeCommand(append(args, "down", "-v")...).Run() }()
		out = runFixture(t, rt.ComposeCommandContext(ctx, append(args, "up", "--no-color", "--exit-code-from", workspaceModuleName)...))
	}
	t.Logf("%s", out)
	for _, want := range []string{"project escape refused", "write refused at"} {
		if !strings.Contains(out, want) {
			t.Errorf("workload did not report %q", want)
		}
	}

	// The host keeps everything beyond the cap (plus a little engine state).
	after := freeBytes(t, mount)
	if after+limit+(128<<20) < before || after < 512<<20 {
		t.Errorf("host free space went from %d to %d with a %d byte cap", before, after, limit)
	}

	usage, err := workspaceUsage(ctx, rt)
	if err != nil || !strings.Contains(usage, volume) {
		t.Errorf("usage does not list %s: %q, %v", volume, usage, err)
	}
}

func TestRuntimeWorkspaceQuotaRefusesWithoutSupport(t *testing.T) {
	engine, mount := workspaceQuotaFixture(t)
	if mount != "" {
		t.Skip("engine with quota support")
	}
	rt := catalog.ContainerRuntime{EngineBin: engine}
	_, err := decideWorkspaceDisk(context.Background(), rt, 1<<30, "/unused", false, probeWorkspaceVolume)
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "quota") {
		t.Fatalf("want a refusal that names the missing quota support, got %v", err)
	}
	t.Log(err)
	disk, err := decideWorkspaceDisk(context.Background(), rt, 1<<30, "/unused", true, probeWorkspaceVolume)
	if err != nil || !disk.uncapped {
		t.Fatalf("owner opt-in: %+v, %v", disk, err)
	}

	// The opt-in is for visible usage, so the engine must report a size.
	volume, err := newWorkspaceVolumeName()
	if err != nil {
		t.Fatal(err)
	}
	runFixture(t, rt.Volume(context.Background(), "create", volume))
	defer func() { _ = rt.Volume(context.Background(), "rm", volume).Run() }()
	usage, err := workspaceUsage(context.Background(), rt)
	if err != nil || !strings.Contains(usage, volume+"\t0B") {
		t.Fatalf("usage of an uncapped volume: %q, %v", usage, err)
	}
}
