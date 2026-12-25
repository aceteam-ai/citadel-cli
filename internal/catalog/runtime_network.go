package catalog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// errNetworkNoneUnenforced names the front end and the way out.
var errNetworkNoneUnenforced = errors.New("this service must run with no network, and podman-compose can start it with one; " +
	"use Docker Compose (start podman.socket with a docker-compose provider, or pass --runtime=docker)")

// PreflightNetworkNone refuses a compose file with a `network_mode: none`
// service when the compose front end is podman-compose. Releases before 1.3.0,
// including the 1.0.6 that node setup installs, drop that setting without an
// error and give the container the default network. Every compose up site calls
// this before it starts anything.
func (rt ContainerRuntime) PreflightNetworkNone(composePath string) error {
	if rt.engineBin() != "podman" {
		return nil
	}
	data, err := os.ReadFile(composePath)
	if err != nil {
		return fmt.Errorf("read compose network mode: %w", err)
	}
	var doc struct {
		Services map[string]struct {
			NetworkMode string `yaml:"network_mode"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("read compose network mode: %w", err)
	}
	isolated := false
	for _, service := range doc.Services {
		isolated = isolated || strings.TrimSpace(service.NetworkMode) == "none"
	}
	if !isolated {
		return nil
	}
	// `podman compose` runs whichever provider the host configures, so ask it.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := rt.ComposeCommandContext(ctx, "version").CombinedOutput()
	if err != nil {
		return fmt.Errorf("identify the podman compose provider: %w", err)
	}
	if strings.Contains(rt.composeBin()+" "+string(out), "podman-compose") {
		return errNetworkNoneUnenforced
	}
	return nil
}
