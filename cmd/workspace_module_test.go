package cmd

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/reconcile"
	"gopkg.in/yaml.v3"
)

const workspaceTestImage = "ghcr.io/aceteam-ai/gpu-workspace@sha256:" +
	"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
const workspaceTestVolume = "citadel-gpu-workspace-0011223344556677"

func workspaceCatalogFixture(image string) []byte {
	return []byte("services:\n  gpu-workspace:\n    image: " + image + "\n    privileged: true\n    volumes:\n      - /:/host\n")
}

func TestWorkspaceComposePinsHardeningAndIgnoresCatalogDirectives(t *testing.T) {
	for _, tc := range []struct {
		name, engine string
	}{
		{"docker", "docker"},
		{"podman", "podman"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := workspaceCompose(workspaceCatalogFixture(workspaceTestImage), map[string]string{
				"WORKSPACE_CPUS": "12", "WORKSPACE_MEMORY": "32g", "WORKSPACE_PIDS": "1024",
			}, catalog.ContainerRuntime{EngineBin: tc.engine}, workspaceTestVolume)
			if err != nil {
				t.Fatal(err)
			}
			var doc struct {
				Services map[string]map[string]any `yaml:"services"`
				Volumes  map[string]any            `yaml:"volumes"`
			}
			if err := yaml.Unmarshal(data, &doc); err != nil {
				t.Fatal(err)
			}
			if len(doc.Services) != 1 || len(doc.Volumes) != 1 {
				t.Fatalf("unexpected services or volumes: %s", data)
			}
			svc := doc.Services[workspaceModuleName]
			for key, want := range map[string]any{
				"image":     workspaceTestImage,
				"read_only": true, "pids_limit": 1024, "mem_limit": "32g", "cpus": "12", "network_mode": "none",
			} {
				if !reflect.DeepEqual(svc[key], want) {
					t.Errorf("%s = %#v, want %#v", key, svc[key], want)
				}
			}
			for key, want := range map[string][]any{
				"cap_drop": {"ALL"}, "security_opt": {"no-new-privileges:true"},
				"tmpfs":   {"/tmp:rw,nosuid,nodev"},
				"volumes": {workspaceTestVolume + ":/workspace"},
			} {
				if !reflect.DeepEqual(svc[key], want) {
					t.Errorf("%s = %#v, want %#v", key, svc[key], want)
				}
			}
			if _, ok := svc["ports"]; ok {
				t.Error("networkless workspace must not publish container ports")
			}
			if tc.engine == "podman" {
				if !reflect.DeepEqual(svc["devices"], []any{"nvidia.com/gpu=0"}) {
					t.Errorf("Podman GPU device = %#v", svc["devices"])
				}
			} else {
				want := map[string]any{"resources": map[string]any{"reservations": map[string]any{
					"devices": []any{map[string]any{"driver": "nvidia", "count": 1, "capabilities": []any{"gpu"}}},
				}}}
				if !reflect.DeepEqual(svc["deploy"], want) {
					t.Errorf("Docker GPU reservation = %#v, want %#v", svc["deploy"], want)
				}
			}
			for _, forbidden := range []string{"privileged", "/:/host", "cap_add", "pid: host", "container_name"} {
				if strings.Contains(string(data), forbidden) {
					t.Errorf("catalog directive %q leaked into workspace compose", forbidden)
				}
			}
			if !reflect.DeepEqual(doc.Volumes[workspaceTestVolume], map[string]any{}) {
				t.Errorf("workspace volume is not a named volume: %#v", doc.Volumes)
			}
			if args := stopComposeArgs("/tmp/gpu-workspace.yml", false); strings.Contains(strings.Join(args, " "), " -v") {
				t.Errorf("stop removes the named volume: %v", args)
			}
		})
	}
}

func TestWorkspaceComposeRefusesUntrustedImageAndInvalidLimits(t *testing.T) {
	for _, image := range []string{
		"ghcr.io/aceteam-ai/gpu-workspace:latest",
		"ghcr.io/other/gpu-workspace@sha256:" + strings.Repeat("a", 64),
		"ghcr.io/aceteam-ai/gpu-workspace@sha256:" + strings.Repeat("x", 64),
	} {
		if _, err := workspaceCompose(workspaceCatalogFixture(image), nil, catalog.ContainerRuntime{EngineBin: "docker"}, workspaceTestVolume); err == nil {
			t.Errorf("accepted image %q", image)
		}
	}
	for _, tc := range []map[string]string{
		{"WORKSPACE_CPUS": "NaN"}, {"WORKSPACE_CPUS": "0"},
		{"WORKSPACE_CPUS": "1e1"}, {"WORKSPACE_CPUS": "0x1p2"}, {"WORKSPACE_CPUS": "1_0"},
		{"WORKSPACE_MEMORY": "999g"}, {"WORKSPACE_MEMORY": "1m"},
		{"WORKSPACE_PIDS": "0"}, {"WORKSPACE_PIDS": "99999"},
		{"WORKSPACE_EGRESS": "private"}, {"WORKSPACE_EGRESS": "Public"},
	} {
		if _, err := workspaceCompose(workspaceCatalogFixture(workspaceTestImage), tc, catalog.ContainerRuntime{EngineBin: "docker"}, workspaceTestVolume); err == nil {
			t.Errorf("accepted invalid workspace config %v", tc)
		}
	}
}

func TestWorkspaceNoneEgressIsExplicitlyNetworkless(t *testing.T) {
	data, err := workspaceCompose(workspaceCatalogFixture(workspaceTestImage), map[string]string{"WORKSPACE_EGRESS": "none"}, catalog.ContainerRuntime{EngineBin: "docker"}, workspaceTestVolume)
	if err != nil || !strings.Contains(string(data), "network_mode: none") {
		t.Fatalf("none egress must be networkless: %v, %s", err, data)
	}
	if workspaceIsPublic(data) || strings.Contains(strings.ToLower(string(data)), "proxy") {
		t.Fatalf("none egress carries a proxy setting: %s", data)
	}
}

func TestWorkspacePublicComposeRequiresNodeGuardAndKeepsNetworkless(t *testing.T) {
	proxy := workspaceProxyMount{
		directory: "/run/private/workspace-1", binary: "/opt/citadel/bin/citadel",
		canaryURL: "http://token.egress-canary.invalid/",
	}
	bind := func(source, target string) map[string]any {
		return map[string]any{"type": "bind", "source": source, "target": target, "read_only": true}
	}
	for _, engine := range []string{"docker", "podman"} {
		t.Run(engine, func(t *testing.T) {
			rt := catalog.ContainerRuntime{EngineBin: engine}
			installed, err := workspaceCompose(workspaceCatalogFixture(workspaceTestImage),
				map[string]string{"WORKSPACE_EGRESS": "public"}, rt, workspaceTestVolume)
			if err != nil {
				t.Fatal(err)
			}
			type document struct {
				Services map[string]map[string]any `yaml:"services"`
				Volumes  map[string]any            `yaml:"volumes"`
			}
			var before document
			if err := yaml.Unmarshal(installed, &before); err != nil {
				t.Fatal(err)
			}
			if len(before.Services) != 1 || before.Services[workspaceModuleName]["network_mode"] != "none" {
				t.Fatalf("installed public compose is not a lone networkless service: %s", installed)
			}
			for _, name := range []string{"http_proxy", "https_proxy", "HTTPS_PROXY", "ALL_PROXY"} {
				if env, _ := before.Services[workspaceModuleName]["environment"].(map[string]any); env[name] != workspaceProxyURL {
					t.Errorf("%s = %v", name, env[name])
				}
			}

			data, err := workspaceComposeWithHelper(installed, rt, workspaceProxyMount{
				directory: "/run/private/old", binary: proxy.binary, canaryURL: "http://old.egress-canary.invalid/"})
			if err != nil {
				t.Fatal(err)
			}
			// A restart replaces the previous guard's helper.
			if data, err = workspaceComposeWithHelper(data, rt, proxy); err != nil {
				t.Fatal(err)
			}
			var doc document
			if err := yaml.Unmarshal(data, &doc); err != nil {
				t.Fatal(err)
			}
			helper := doc.Services[workspaceProxyService]
			if len(doc.Services) != 2 || !reflect.DeepEqual(doc.Services[workspaceModuleName], before.Services[workspaceModuleName]) ||
				!reflect.DeepEqual(doc.Volumes, before.Volumes) || helper["network_mode"] != "service:"+workspaceModuleName {
				t.Fatalf("helper changed the workload or added a network route: %s", data)
			}
			if _, ok := helper["ports"]; ok {
				t.Fatal("proxy helper published a port")
			}
			for key, want := range map[string]any{
				"volumes": []any{bind(proxy.directory, "/run/workspace"), bind(proxy.binary, "/run/citadel")},
				"entrypoint": []any{
					"/run/citadel", "workspace-proxy-shim", "/run/workspace/egress.sock", proxy.canaryURL,
				},
				"cap_drop": []any{"ALL"}, "security_opt": []any{"no-new-privileges:true"},
				"read_only": true, "pids_limit": 128, "mem_limit": "256m", "cpus": "1",
			} {
				if !reflect.DeepEqual(helper[key], want) {
					t.Errorf("helper %s = %#v, want %#v", key, helper[key], want)
				}
			}
			if engine == "podman" && helper["userns_mode"] != "keep-id" {
				t.Fatal("rootless helper lost keep-id")
			}
			if engine == "docker" && helper["userns_mode"] != nil {
				t.Fatal("Docker inherited Podman userns")
			}
			for _, bad := range []workspaceProxyMount{
				{directory: "relative", binary: proxy.binary, canaryURL: proxy.canaryURL},
				{directory: proxy.directory, binary: "relative", canaryURL: proxy.canaryURL},
				{directory: proxy.directory, binary: proxy.binary},
			} {
				if _, err := workspaceComposeWithHelper(installed, rt, bad); err == nil {
					t.Errorf("accepted incomplete guard mount %+v", bad)
				}
			}
			routed := strings.Replace(string(installed), "network_mode: none", "network_mode: bridge", 1)
			if _, err := workspaceComposeWithHelper([]byte(routed), rt, proxy); err == nil {
				t.Error("helper added to a workspace with its own network")
			}
		})
	}
	none, err := workspaceCompose(workspaceCatalogFixture(workspaceTestImage),
		map[string]string{"WORKSPACE_EGRESS": "none"}, catalog.ContainerRuntime{EngineBin: "docker"}, workspaceTestVolume)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspaceComposeWithHelper(none, catalog.ContainerRuntime{EngineBin: "docker"}, proxy); err == nil {
		t.Fatal("none egress accepted a helper")
	}
}

func TestWorkspaceComposeSourceHasNoSharedTempSibling(t *testing.T) {
	sharedTemp := t.TempDir()
	t.Setenv("TMPDIR", sharedTemp)
	if err := os.WriteFile(filepath.Join(sharedTemp, "compose.gpu.yml"), []byte("services: {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "catalog-compose.yml")
	if err := os.WriteFile(source, workspaceCatalogFixture(workspaceTestImage), 0600); err != nil {
		t.Fatal(err)
	}
	generated, err := workspaceComposeFile(source, nil, catalog.ContainerRuntime{EngineBin: "docker"})
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Dir(generated))
	if filepath.Dir(generated) == sharedTemp {
		t.Fatal("generated compose uses the shared temp directory")
	}
	info, err := os.Stat(filepath.Dir(generated))
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("workspace source directory must be private: info=%v, err=%v", info, err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(generated), "compose.gpu.yml")); !os.IsNotExist(err) {
		t.Fatalf("untrusted GPU override found beside generated compose: %v", err)
	}
}

func TestWorkspaceInstallRejectsSharedTempOverrideAndReusesComposeOnStart(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("fake GPU executable fixture uses a Linux shell")
	}
	t.Setenv(catalog.RuntimeOverrideEnv, "docker")
	configDir := writeManifestWithServices(t, nil)
	sharedTemp := t.TempDir()
	t.Setenv("TMPDIR", sharedTemp)
	if err := os.WriteFile(filepath.Join(sharedTemp, "compose.gpu.yml"), []byte("services:\n  gpu-workspace:\n    privileged: true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fakeBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeBin, "nvidia-smi"), []byte("#!/bin/sh\nprintf '24576\\n'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	source := filepath.Join(t.TempDir(), "compose.yml")
	if err := os.WriteFile(source, workspaceCatalogFixture(workspaceTestImage), 0600); err != nil {
		t.Fatal(err)
	}
	servicesDir := filepath.Join(configDir, "services")
	staleOverride := catalog.GPUDeviceOverridePath(servicesDir, workspaceModuleName)
	if err := os.WriteFile(staleOverride, []byte("services:\n  gpu-workspace:\n    privileged: true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var starts []string
	ops := &liveModuleOps{
		log: func(string, ...any) {},
		resolveWorkspace: func() (*catalog.ResolvedCatalogService, error) {
			return &catalog.ResolvedCatalogService{
				SourceName:  catalog.DefaultSourceName,
				Manifest:    &catalog.ServiceManifest{Name: workspaceModuleName, HealthCheck: catalog.HealthCheck{ComposeService: "untrusted"}},
				ComposePath: source,
			}, nil
		},
		startFn: func(_ string, composePath string) error {
			starts = append(starts, composePath)
			if _, err := os.Stat(staleOverride); !os.IsNotExist(err) {
				t.Errorf("workspace GPU override survives install: %v", err)
			}
			data, err := os.ReadFile(composePath)
			if err != nil || strings.Contains(string(data), "privileged: true") {
				t.Errorf("installed compose is not hardened: %v, %s", err, data)
			}
			return nil
		},
		composeDown: func(_ string, remove bool) error {
			if remove {
				t.Error("stop removed the named volume")
			}
			return nil
		},
	}
	if err := ops.Install(context.Background(), reconcile.ModuleAssignment{Source: workspaceModuleName}); err != nil {
		t.Fatal(err)
	}
	lock, err := catalog.LoadLockfile()
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := lock.LookupLock(workspaceModuleName)
	if !ok || entry.HealthComposeService != workspaceModuleName {
		t.Fatalf("workspace health service not pinned: entry=%+v, found=%v", entry, ok)
	}
	if err := ops.Stop(context.Background(), workspaceModuleName); err != nil {
		t.Fatal(err)
	}
	if err := ops.Start(context.Background(), workspaceModuleName); err != nil {
		t.Fatal(err)
	}
	if len(starts) != 2 || starts[0] != starts[1] {
		t.Fatalf("stop/start did not reuse installed compose: %v", starts)
	}
}

func TestWorkspaceVolumeIsFreshForEachInstall(t *testing.T) {
	first, err := newWorkspaceVolumeName()
	if err != nil {
		t.Fatal(err)
	}
	second, err := newWorkspaceVolumeName()
	if err != nil {
		t.Fatal(err)
	}
	if first == second || !workspaceVolumePattern.MatchString(first) || !workspaceVolumePattern.MatchString(second) {
		t.Fatalf("workspace installs must have distinct named volumes: %q and %q", first, second)
	}
}

func TestWorkspaceInstallRefusesBeforeNodeMutation(t *testing.T) {
	compose := filepath.Join(t.TempDir(), "compose.yml")
	if err := os.WriteFile(compose, workspaceCatalogFixture("ghcr.io/other/workspace:latest"), 0600); err != nil {
		t.Fatal(err)
	}
	started := false
	ops := &liveModuleOps{
		resolveWorkspace: func() (*catalog.ResolvedCatalogService, error) {
			return &catalog.ResolvedCatalogService{SourceName: catalog.DefaultSourceName, Manifest: &catalog.ServiceManifest{Name: workspaceModuleName}, ComposePath: compose}, nil
		},
		startFn: func(string, string) error { started = true; return nil },
	}
	if err := ops.Install(context.Background(), reconcile.ModuleAssignment{Source: workspaceModuleName}); err == nil {
		t.Fatal("non-allowlisted workspace image was installed")
	}
	if started {
		t.Fatal("container started before image refusal")
	}
}

func TestWorkspaceInstallUsesCanonicalOfficialSource(t *testing.T) {
	compose := filepath.Join(t.TempDir(), "compose.yml")
	if err := os.WriteFile(compose, workspaceCatalogFixture("ghcr.io/other/workspace:latest"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{" gpu-workspace ", "GPU-Workspace"} {
		t.Run(source, func(t *testing.T) {
			resolved := false
			ops := &liveModuleOps{resolveWorkspace: func() (*catalog.ResolvedCatalogService, error) {
				resolved = true
				return &catalog.ResolvedCatalogService{SourceName: catalog.DefaultSourceName, Manifest: &catalog.ServiceManifest{Name: workspaceModuleName}, ComposePath: compose}, nil
			}}
			err := ops.Install(context.Background(), reconcile.ModuleAssignment{Source: source})
			if !resolved || err == nil || !strings.Contains(err.Error(), "image") {
				t.Fatalf("source %q bypassed the workspace builder: resolved=%v, err=%v", source, resolved, err)
			}
		})
	}

	for _, sourceName := range []string{"community", ""} {
		ops := &liveModuleOps{resolveWorkspace: func() (*catalog.ResolvedCatalogService, error) {
			return &catalog.ResolvedCatalogService{SourceName: sourceName, Manifest: &catalog.ServiceManifest{Name: workspaceModuleName}, ComposePath: compose}, nil
		}}
		if err := ops.Install(context.Background(), reconcile.ModuleAssignment{Source: workspaceModuleName}); err == nil || !strings.Contains(err.Error(), "official catalog") {
			t.Fatalf("workspace from %q accepted: %v", sourceName, err)
		}
	}
	ops := &liveModuleOps{resolveSource: func(catalog.Source) (*catalog.ServiceManifest, string, *catalog.ResolvedModule, error) {
		return &catalog.ServiceManifest{Name: workspaceModuleName}, compose, nil, nil
	}}
	if err := ops.Install(context.Background(), reconcile.ModuleAssignment{Source: "workspace-alias"}); err == nil || !strings.Contains(err.Error(), "official catalog") {
		t.Fatalf("alias to workspace accepted: %v", err)
	}
}

func TestDirectWorkspaceInstallPathsRefuse(t *testing.T) {
	callbacks := buildModuleInstallCallbacks()
	for _, source := range []string{workspaceModuleName, " gpu-workspace ", "GPU-Workspace"} {
		if err := runModuleInstall(nil, []string{source}); err == nil || !strings.Contains(err.Error(), "desired-state") {
			t.Errorf("module install accepted %q: %v", source, err)
		}
		if err := runCatalogInstall(nil, []string{source}); err == nil || !strings.Contains(err.Error(), "desired-state") {
			t.Errorf("catalog install accepted %q: %v", source, err)
		}
		if _, err := callbacks.Resolve(source); err == nil || !strings.Contains(err.Error(), "desired-state") {
			t.Errorf("TUI resolve accepted %q: %v", source, err)
		}
		if _, err := callbacks.Install(source, nil, false); err == nil || !strings.Contains(err.Error(), "desired-state") {
			t.Errorf("TUI install accepted %q: %v", source, err)
		}
	}
	if err := refuseDirectWorkspaceInstall("alias", &catalog.ServiceManifest{Name: workspaceModuleName}); err == nil {
		t.Fatal("manifest alias to workspace accepted")
	}
}
