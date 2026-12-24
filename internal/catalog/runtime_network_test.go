package catalog

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestPreflightNetworkNone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake compose front ends are shell scripts")
	}
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	none := write("none.yml", "services:\n  a:\n    image: x\n  b:\n    network_mode: \"none\"\n", 0600)
	bridge := write("bridge.yml", "services:\n  a:\n    network_mode: bridge\n", 0600)
	dockerProvider := write("docker-provider", "#!/bin/sh\necho 'Docker Compose version v2.38.2'\n", 0700)
	podmanProvider := write("podman-provider", "#!/bin/sh\necho 'podman-compose version: 1.0.6'\n", 0700)
	broken := write("broken", "#!/bin/sh\nexit 1\n", 0700)

	podman := func(bin string) ContainerRuntime {
		return ContainerRuntime{EngineBin: "podman", Bin: bin, ComposePrefix: []string{"compose"}}
	}
	for name, tc := range map[string]struct {
		rt      ContainerRuntime
		path    string
		refused bool
	}{
		"docker":                          {ContainerRuntime{EngineBin: "docker", Bin: broken}, none, false},
		"podman with docker-compose":      {podman(dockerProvider), none, false},
		"podman with podman-compose":      {podman(podmanProvider), none, true},
		"podman-compose, ordinary module": {podman(podmanProvider), bridge, false},
		"unidentified provider":           {podman(broken), none, true},
		"unreadable compose":              {podman(dockerProvider), filepath.Join(dir, "missing.yml"), true},
	} {
		if err := tc.rt.PreflightNetworkNone(tc.path); (err != nil) != tc.refused {
			t.Errorf("%s: err = %v, want refused=%v", name, err, tc.refused)
		}
	}
	if err := podman(podmanProvider).PreflightNetworkNone(none); !errors.Is(err, errNetworkNoneUnenforced) {
		t.Errorf("refusal does not name the cause: %v", err)
	}
}
