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
		name, engine, gpuKey string
		gpuValue             any
	}{
		{"docker", "docker", "gpus", 1},
		{"podman", "podman", "devices", []any{"nvidia.com/gpu=0"}},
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
				"read_only": true, "pids_limit": 1024, "mem_limit": "32g", "cpus": "12",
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
			if !reflect.DeepEqual(svc[tc.gpuKey], tc.gpuValue) {
				t.Errorf("%s = %#v, want %#v", tc.gpuKey, svc[tc.gpuKey], tc.gpuValue)
			}
			for _, forbidden := range []string{"privileged", "network_mode", "/:/host", "cap_add", "pid: host", "container_name"} {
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
		{"WORKSPACE_MEMORY": "999g"}, {"WORKSPACE_MEMORY": "1m"},
		{"WORKSPACE_PIDS": "0"}, {"WORKSPACE_PIDS": "99999"},
		{"WORKSPACE_EGRESS": "none"}, {"WORKSPACE_EGRESS": "private"},
	} {
		if _, err := workspaceCompose(workspaceCatalogFixture(workspaceTestImage), tc, catalog.ContainerRuntime{EngineBin: "docker"}, workspaceTestVolume); err == nil {
			t.Errorf("accepted invalid workspace config %v", tc)
		}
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
		resolveSource: func(catalog.Source) (*catalog.ServiceManifest, string, *catalog.ResolvedModule, error) {
			return &catalog.ServiceManifest{Name: workspaceModuleName}, compose, nil, nil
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
