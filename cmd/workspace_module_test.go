package cmd

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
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
				"ports":   {"127.0.0.1::8888", "127.0.0.1::22"},
			} {
				if !reflect.DeepEqual(svc[key], want) {
					t.Errorf("%s = %#v, want %#v", key, svc[key], want)
				}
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
		{"WORKSPACE_EGRESS": "public"}, {"WORKSPACE_EGRESS": "private"},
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
