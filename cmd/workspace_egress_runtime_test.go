package cmd

import (
	"context"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/reconcile"
	"gopkg.in/yaml.v3"
)

// TestWorkspaceEgressRuntime installs a workspace on a real engine through the
// module operations and checks its network from inside the container. It is
// opt-in and runs in CI (.github/workflows/workspace-egress.yml); it creates
// and removes containers, so do not point it at a node's own engine.
//
// WORKSPACE_EGRESS_RUNTIME_ENGINE is docker or podman, _IMAGE a pinned image
// with a long-running default command and a shell with wget, and
// WORKSPACE_PROXY_BINARY a static Citadel binary.
func TestWorkspaceEgressRuntime(t *testing.T) {
	engine := os.Getenv("WORKSPACE_EGRESS_RUNTIME_ENGINE")
	if engine == "" {
		t.Skip("set WORKSPACE_EGRESS_RUNTIME_ENGINE to docker or podman")
	}
	image, binary := os.Getenv("WORKSPACE_EGRESS_RUNTIME_IMAGE"), os.Getenv("WORKSPACE_PROXY_BINARY")
	if (engine != "docker" && engine != "podman") || !filepath.IsAbs(binary) ||
		!regexp.MustCompile(`^[a-z0-9][a-z0-9./-]*@sha256:[a-f0-9]{64}$`).MatchString(image) {
		t.Fatal("an engine, a pinned image and an absolute static Citadel binary are required")
	}
	if os.Getuid() <= 0 {
		t.Fatal("run the fixture as a non-root user")
	}
	// The module operations use a scratch home; the engine keeps its own.
	// TestMain and the manifest helper redirect HOME and the XDG directories.
	account, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(catalog.RuntimeOverrideEnv, engine)
	writeManifestWithServices(t, nil)
	// A hosted runner's storage cannot enforce a disk limit; the quota fixture
	// covers that. The owner's opt-in lands in the scratch node directory.
	uncapped := newPermissionWorkspaceUncappedDiskCommand(nodePermissionsDir)
	uncapped.SetArgs([]string{"enable"})
	if err := uncapped.Execute(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_DATA_HOME", filepath.Join(account.HomeDir, ".local", "share"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(account.HomeDir, ".config"))
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/"+account.Uid)
	rt := catalog.SelectContainerRuntime()
	if rt.EngineBin != engine {
		t.Fatalf("selected engine %q", rt.EngineBin)
	}
	if engine == "podman" {
		out, err := rt.EngineCommand("info", "--format", "{{.Host.Security.Rootless}}").CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "true" {
			t.Fatalf("the fixture requires rootless Podman: %v: %s", err, out)
		}
	}
	fakeBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeBin, "nvidia-smi"), []byte("#!/bin/sh\nprintf '24576\\n'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	previousPattern := workspaceImagePattern
	workspaceImagePattern = regexp.MustCompile("^" + regexp.QuoteMeta(image) + "$")
	previousEgress := nodeWorkspaceEgress
	nodeWorkspaceEgress = newWorkspaceEgress()
	nodeWorkspaceEgress.binary = func() (string, error) { return binary, nil }
	runDir, err := os.MkdirTemp("", "ws")
	if err != nil {
		t.Fatal(err)
	}
	nodeWorkspaceEgress.runDir = func() string { return filepath.Join(runDir, "run") }
	t.Cleanup(func() {
		nodeWorkspaceEgress.close()
		workspaceImagePattern, nodeWorkspaceEgress = previousPattern, previousEgress
		os.RemoveAll(runDir)
	})
	worker, stopWorker := context.WithCancel(context.Background())
	defer stopWorker()
	nodeWorkspaceEgress.enable(worker)

	source := filepath.Join(t.TempDir(), "compose.yml")
	if err := os.WriteFile(source, workspaceCatalogFixture(image), 0600); err != nil {
		t.Fatal(err)
	}
	var composePath string
	ops := newLiveModuleOps(t.Logf)
	ops.resolveWorkspace = func() (*catalog.ResolvedCatalogService, error) {
		return &catalog.ResolvedCatalogService{
			SourceName: catalog.DefaultSourceName, ComposePath: source,
			Manifest: &catalog.ServiceManifest{Name: workspaceModuleName},
		}, nil
	}
	start := ops.startFn
	ops.startFn = func(name, path string) error {
		composePath = path
		dropWorkspaceGPU(t, path)
		return start(name, path)
	}
	t.Cleanup(func() {
		if composePath != "" {
			if _, err := os.Stat(composePath); err == nil {
				_ = stopServiceByCompose(composePath, true)
			}
		}
	})
	inside := func(script string) string {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		out, err := rt.ComposeCommandContext(ctx, "-f", composePath, "exec", "-T", workspaceModuleName, "sh", "-c", script).CombinedOutput()
		if err != nil {
			return "FAILED " + string(out)
		}
		return string(out)
	}
	health := func() reconcile.ModuleHealth {
		modules, err := ops.listCatalogInstalled(context.Background())
		if err != nil || len(modules) != 1 {
			t.Fatalf("installed modules = %+v, %v", modules, err)
		}
		return modules[0].Health
	}
	const (
		fetch  = "wget -T 15 -O /dev/null http://"
		direct = "unset http_proxy https_proxy all_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY; wget -T 5 -O /dev/null http://"
	)
	refused := func(when string) {
		t.Helper()
		for _, target := range []string{"1.1.1.1/", "example.com/", "10.0.0.1/", "169.254.169.254/"} {
			if out := inside(direct + target); !strings.HasPrefix(out, "FAILED") {
				t.Errorf("%s: direct dial to %s got out: %s", when, target, out)
			}
		}
	}

	// The default CPU limit is above what a hosted runner has.
	assignment := func(egress string) reconcile.ModuleAssignment {
		return reconcile.ModuleAssignment{Source: workspaceModuleName, Config: map[string]string{
			"WORKSPACE_EGRESS": egress, "WORKSPACE_CPUS": "2", "WORKSPACE_MEMORY": "1g",
		}}
	}
	// podman-compose can drop `network_mode: none`, so nothing may be installed.
	if os.Getenv("PODMAN_COMPOSE_PROVIDER") == "podman-compose" {
		for _, egress := range []string{"public", "none"} {
			err := ops.Install(worker, assignment(egress))
			if err == nil || !strings.Contains(err.Error(), "podman-compose") {
				t.Errorf("%s workspace on podman-compose: %v", egress, err)
			}
		}
		if composePath != "" {
			t.Error("a refused workspace reached its start")
		}
		return
	}
	if err := ops.Install(worker, assignment("public")); err != nil {
		t.Fatal(err)
	}
	if out := inside("echo ready"); !strings.Contains(out, "ready") {
		t.Fatalf("cannot run a command in the workspace: %s", out)
	}
	if out := inside(fetch + "example.com/"); strings.HasPrefix(out, "FAILED") {
		t.Errorf("public request failed: %s", out)
	}
	tunnel := inside("(printf 'CONNECT example.com:443 HTTP/1.1\\r\\nHost: example.com:443\\r\\n\\r\\n'; sleep 5) | nc 127.0.0.1 3128 | head -n1")
	if !strings.Contains(tunnel, " 200 ") {
		t.Errorf("public tunnel refused: %s", tunnel)
	}
	conn, err := net.Dial("udp", "1.1.1.1:53")
	if err != nil {
		t.Fatal(err)
	}
	own := conn.LocalAddr().(*net.UDPAddr).IP.String()
	conn.Close()
	for _, target := range []string{own, "10.0.0.1", "172.17.0.1", "192.168.0.1", "169.254.169.254", "100.64.0.1"} {
		if out := inside(fetch + target + "/"); !strings.HasPrefix(out, "FAILED") || !strings.Contains(out, "403") {
			t.Errorf("%s was not refused by the guard: %s", target, out)
		}
	}
	refused("public")
	if got := health(); got != reconcile.HealthRunning {
		t.Errorf("health = %s", got)
	}

	// The worker exits: the containers stay up and lose their only route. The
	// next worker restores it.
	stopWorker()
	if out := inside(fetch + "example.com/"); !strings.HasPrefix(out, "FAILED") {
		t.Errorf("workspace kept its route after the worker stopped: %s", out)
	}
	next, stopNext := context.WithCancel(context.Background())
	defer stopNext()
	nodeWorkspaceEgress.enable(next)
	if got := health(); got != reconcile.HealthError {
		t.Errorf("health without a guard = %s", got)
	}
	if err := ops.Start(next, workspaceModuleName); err != nil {
		t.Fatal(err)
	}
	if out := inside(fetch + "example.com/"); strings.HasPrefix(out, "FAILED") {
		t.Errorf("public request failed after a worker restart: %s", out)
	}

	if err := ops.Install(next, assignment("none")); err != nil {
		t.Fatal(err)
	}
	if out := inside("echo ready"); !strings.Contains(out, "ready") {
		t.Fatalf("cannot run a command in the no-network workspace: %s", out)
	}
	refused("none")
	if out := inside("http_proxy=" + workspaceProxyURL + " " + fetch + "example.com/"); !strings.HasPrefix(out, "FAILED") {
		t.Errorf("no-network workspace has a proxy: %s", out)
	}
	if err := ops.Uninstall(next, workspaceModuleName); err != nil {
		t.Fatal(err)
	}
}

// dropWorkspaceGPU removes the GPU request, which a CI host cannot satisfy.
func dropWorkspaceGPU(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	service := doc["services"].(map[string]any)[workspaceModuleName].(map[string]any)
	delete(service, "deploy")
	delete(service, "devices")
	if data, err = yaml.Marshal(doc); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}
