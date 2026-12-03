package apps

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
)

const webUIName = "ollama-webui"
const webUIMigrationLabel = "ai.aceteam.citadel.webui-migration"
const webUIPendingLabel = "ai.aceteam.citadel.webui-pending"

// PendingWebUIManifest marks a fresh host-network install so an interrupted
// docker run can only be adopted after its settings are checked.
func PendingWebUIManifest() AppManifest {
	manifest := OllamaWebUIManifest(true)
	manifest.Labels = map[string]string{webUIPendingLabel: "1"}
	return manifest
}

func pendingWebUIRecoveryError() error {
	return fmt.Errorf("web UI installation needs manual recovery; run citadel app uninstall ollama-webui")
}

func inspectPendingWebUI(ctx context.Context, runner CommandRunner) (webUIContainer, bool, error) {
	output, err := runner.Run(ctx, "docker", "inspect", "--format", "{{json .}}", ContainerName(webUIName))
	if err != nil {
		lower := strings.ToLower(output + " " + err.Error())
		if strings.Contains(lower, "no such object") || strings.Contains(lower, "no such container") || strings.Contains(lower, "not found") {
			return webUIContainer{}, false, nil
		}
		return webUIContainer{}, false, fmt.Errorf("could not inspect pending web UI container")
	}
	var current webUIContainer
	if json.Unmarshal([]byte(output), &current) != nil || current.ID == "" {
		return webUIContainer{}, false, fmt.Errorf("could not inspect pending web UI container")
	}
	return current, true, nil
}

// RecoverPendingWebUI completes a recorded fresh install after interruption.
// An existing container is adopted only when its label and full host shape
// match the pending record. Other containers are never changed here.
func RecoverPendingWebUI(ctx context.Context, runner CommandRunner, state *State) error {
	installed, ok := state.Get(webUIName)
	if !ok || installed.ContainerID != "" {
		return nil
	}
	if !installed.HostNetwork || runtime.GOOS != "linux" {
		return pendingWebUIRecoveryError()
	}
	dataDir, err := AppDataDir(webUIName)
	if err != nil {
		return err
	}
	current, exists, err := inspectPendingWebUI(ctx, runner)
	if err != nil {
		return err
	}
	if exists {
		if current.Config.Labels[webUIPendingLabel] != "1" ||
			current.Config.Image != installed.Image ||
			len(current.ID) < 12 || !hostWebUIShape(current, installed, dataDir) {
			return pendingWebUIRecoveryError()
		}
		installed.ContainerID = current.ID[:12]
	} else {
		manifest := PendingWebUIManifest()
		if installed.Image != manifest.Image || installed.HostPort <= 0 {
			return pendingWebUIRecoveryError()
		}
		id, err := Install(ctx, runner, manifest, installed.HostPort, dataDir)
		if err != nil {
			return fmt.Errorf("could not resume web UI installation: %w", err)
		}
		installed.ContainerID = id
	}
	state.Set(installed)
	if err := state.Save(); err != nil {
		installed.ContainerID = ""
		state.Set(installed)
		return fmt.Errorf("could not save recovered web UI: %w", err)
	}
	return nil
}

type webUIPortBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

type webUIContainer struct {
	ID     string `json:"Id"`
	Config struct {
		Image  string            `json:"Image"`
		Env    []string          `json:"Env"`
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	State struct {
		Running bool `json:"Running"`
	} `json:"State"`
	HostConfig struct {
		NetworkMode   string                        `json:"NetworkMode"`
		PortBindings  map[string][]webUIPortBinding `json:"PortBindings"`
		RestartPolicy struct {
			Name string `json:"Name"`
		} `json:"RestartPolicy"`
	} `json:"HostConfig"`
	Mounts []struct {
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
	} `json:"Mounts"`
	NetworkSettings struct {
		Networks map[string]json.RawMessage    `json:"Networks"`
		Ports    map[string][]webUIPortBinding `json:"Ports"`
	} `json:"NetworkSettings"`
}

func inspectWebUI(ctx context.Context, runner CommandRunner, name string) (webUIContainer, bool, error) {
	output, err := runner.Run(ctx, "docker", "inspect", "--format", "{{json .}}", name)
	if err != nil {
		return webUIContainer{}, false, nil
	}
	var container webUIContainer
	if err := json.Unmarshal([]byte(output), &container); err != nil || container.ID == "" {
		return webUIContainer{}, false, fmt.Errorf("could not inspect managed web UI")
	}
	return container, true, nil
}

func webUIOwned(container webUIContainer, installed InstalledApp) bool {
	return len(installed.ContainerID) >= 12 && strings.HasPrefix(container.ID, installed.ContainerID) &&
		container.Config.Image == installed.Image
}

func webUIMigrationCreated(container webUIContainer) bool {
	return container.Config.Labels[webUIMigrationLabel] == "1"
}

func webUIEnv(container webUIContainer) string {
	for _, entry := range container.Config.Env {
		if strings.HasPrefix(entry, "OLLAMA_BASE_URL=") {
			return strings.TrimPrefix(entry, "OLLAMA_BASE_URL=")
		}
	}
	return ""
}

func webUIHasEnv(container webUIContainer, value string) bool {
	for _, entry := range container.Config.Env {
		if entry == value {
			return true
		}
	}
	return false
}

// NativeWebUINotice is shown before any start or migration of a legacy native
// Linux UI. The old bridge container is left untouched until explicit opt-in.
const NativeWebUINotice = "Managed web UI cannot reach loopback-only native Ollama from its bridge network. To recreate it with host networking, run: citadel app install ollama-webui --host-network. This shares the host network namespace and can reach other loopback-only services. Alternatively, use citadel-managed Ollama."

// NativeWebUIStatusNotice reports both legacy installs and recorded opt-ins
// whose container has not reached the intended host-network shape.
func NativeWebUIStatusNotice(ctx context.Context, runner CommandRunner, state *State, native bool) (string, error) {
	if !native || runtime.GOOS != "linux" {
		return "", nil
	}
	installed, ok := state.Get(webUIName)
	if !ok {
		return "", nil
	}
	current, exists, err := inspectWebUI(ctx, runner, ContainerName(webUIName))
	if err != nil {
		return "", err
	}
	if !installed.HostNetwork {
		if !exists {
			return "", nil
		}
		dataDir, err := AppDataDir(webUIName)
		if err != nil {
			return "", err
		}
		if webUIOwned(current, installed) && webUIEnv(current) == "http://host.docker.internal:11434" && legacyWebUIShape(current, installed, dataDir) {
			return NativeWebUINotice, nil
		}
		return "", nil
	}
	dataDir, err := AppDataDir(webUIName)
	if err != nil {
		return "", err
	}
	if exists && webUIOwned(current, installed) && hostWebUIShape(current, installed, dataDir) {
		return "", nil
	}
	notice := "host-network opt-in recorded, not yet migrated"
	if installed.ContainerID == "" {
		notice = "host-network opt-in recorded, installation incomplete"
	}
	if installed.NetworkError != "" {
		notice += ": " + installed.NetworkError
	}
	return notice, nil
}

func LegacyNativeWebUINotice(ctx context.Context, runner CommandRunner, state *State, native bool) (bool, error) {
	if !native || runtime.GOOS != "linux" {
		return false, nil
	}
	installed, ok := state.Get(webUIName)
	if !ok || installed.HostNetwork {
		return false, nil
	}
	current, exists, err := inspectWebUI(ctx, runner, ContainerName(webUIName))
	if err != nil || !exists {
		return false, err
	}
	dataDir, err := AppDataDir(webUIName)
	if err != nil {
		return false, err
	}
	return webUIOwned(current, installed) &&
		webUIEnv(current) == "http://host.docker.internal:11434" &&
		legacyWebUIShape(current, installed, dataDir), nil
}

func hostWebUIShape(container webUIContainer, installed InstalledApp, dataDir string) bool {
	return container.HostConfig.NetworkMode == "host" &&
		len(container.HostConfig.PortBindings) == 0 &&
		container.HostConfig.RestartPolicy.Name == "unless-stopped" &&
		len(container.Mounts) == 1 && container.Mounts[0].Source == dataDir+"/data" &&
		container.Mounts[0].Destination == "/app/backend/data" &&
		webUIEnv(container) == "http://127.0.0.1:11434" &&
		webUIHasEnv(container, "HOST=127.0.0.1") &&
		webUIHasEnv(container, fmt.Sprintf("PORT=%d", installed.HostPort))
}

func legacyWebUIShape(container webUIContainer, installed InstalledApp, dataDir string) bool {
	if container.HostConfig.NetworkMode != "default" && container.HostConfig.NetworkMode != "bridge" {
		return false
	}
	if container.HostConfig.RestartPolicy.Name != "unless-stopped" || len(container.NetworkSettings.Networks) != 1 {
		return false
	}
	if _, ok := container.NetworkSettings.Networks["bridge"]; !ok {
		return false
	}
	if len(container.Mounts) != 1 || container.Mounts[0].Source != dataDir+"/data" ||
		container.Mounts[0].Destination != "/app/backend/data" {
		return false
	}
	// Docker clears NetworkSettings.Ports on stop, but HostConfig retains the
	// configured publish. Recovery must recognize a stopped backup.
	bindings := container.HostConfig.PortBindings
	if len(bindings) == 0 {
		bindings = container.NetworkSettings.Ports
	}
	ports := bindings["8080/tcp"]
	if len(ports) != 1 || ports[0].HostIP != "127.0.0.1" ||
		ports[0].HostPort != fmt.Sprint(installed.HostPort) {
		return false
	}
	for port, entries := range bindings {
		if port != "8080/tcp" && len(entries) != 0 {
			return false
		}
	}
	return true
}

// ReconcileOllamaWebUI moves an existing catalog-managed web UI onto the
// engine's private network. The old container is retained until the replacement
// and state are durable. It never mutates a container that differs from the
// recorded managed container.
func ReconcileOllamaWebUI(ctx context.Context, runner CommandRunner, state *State, native bool) error {
	installed, ok := state.Get(webUIName)
	if !ok {
		return nil
	}
	if native && (runtime.GOOS != "linux" || !installed.HostNetwork) {
		return nil
	}
	name := ContainerName(webUIName)
	backup := name + "-migration-backup"
	dataDir, err := AppDataDir(webUIName)
	if err != nil {
		return err
	}
	current, currentExists, err := inspectWebUI(ctx, runner, name)
	if err != nil {
		return err
	}
	previous, backupExists, err := inspectWebUI(ctx, runner, backup)
	if err != nil {
		return err
	}
	manifest := OllamaWebUIManifest(native)
	if backupExists {
		if currentExists && webUIOwned(current, installed) && webUIMigrationCreated(current) &&
			webUIEnv(previous) == "http://host.docker.internal:11434" &&
			previous.Config.Image == installed.Image && legacyWebUIShape(previous, installed, dataDir) &&
			((native && hostWebUIShape(current, installed, dataDir)) ||
				(!native && webUIEnv(current) == manifest.Env["OLLAMA_BASE_URL"])) {
			// State was committed before the process stopped. The replacement is
			// authoritative; finish disposal of the retained old container.
			if _, err := runner.Run(ctx, "docker", "rm", "-f", backup); err != nil {
				return fmt.Errorf("could not clean old web UI container: %w", err)
			}
			return nil
		}
		if !webUIOwned(previous, installed) {
			return fmt.Errorf("web UI migration needs manual recovery")
		}
		if currentExists {
			if !webUIMigrationCreated(current) {
				return fmt.Errorf("web UI migration needs manual recovery")
			}
			if _, err := runner.Run(ctx, "docker", "rm", "-f", name); err != nil {
				return fmt.Errorf("could not remove incomplete web UI replacement: %w", err)
			}
		}
		if _, err := runner.Run(ctx, "docker", "rename", backup, name); err != nil {
			return fmt.Errorf("could not restore web UI container: %w", err)
		}
		if _, err := runner.Run(ctx, "docker", "start", name); err != nil {
			return fmt.Errorf("could not restart web UI container: %w", err)
		}
		current = previous
		current.State.Running = true
		currentExists = true
	}
	if !currentExists || !webUIOwned(current, installed) {
		return fmt.Errorf("web UI container does not match managed state")
	}
	if !current.State.Running {
		return nil // Preserve an operator-stopped app; app start reconciles it later.
	}
	if native {
		if hostWebUIShape(current, installed, dataDir) {
			return nil
		}
	} else {
		wantNetwork, err := composeDefaultNetwork(ctx, runner, manifest.NetworkPeer)
		if err != nil {
			return err
		}
		if webUIEnv(current) == manifest.Env["OLLAMA_BASE_URL"] {
			if _, ok := current.NetworkSettings.Networks[wantNetwork]; ok {
				return nil
			}
		}
	}
	if webUIEnv(current) != "http://host.docker.internal:11434" {
		return fmt.Errorf("web UI has a custom engine endpoint; migration requires manual review")
	}
	if !legacyWebUIShape(current, installed, dataDir) {
		return fmt.Errorf("web UI container has custom settings; migration requires manual review")
	}
	if _, err := runner.Run(ctx, "docker", "rename", name, backup); err != nil {
		return fmt.Errorf("could not retain old web UI container: %w", err)
	}
	rollback := func(cause error, replacement bool) error {
		if replacement {
			if _, err := runner.Run(ctx, "docker", "rm", "-f", name); err != nil {
				return fmt.Errorf("web UI migration failed; manual recovery needed: %w", cause)
			}
		}
		if _, err := runner.Run(ctx, "docker", "rename", backup, name); err != nil {
			return fmt.Errorf("web UI migration failed; manual recovery needed: %w", cause)
		}
		if _, err := runner.Run(ctx, "docker", "start", name); err != nil {
			return fmt.Errorf("web UI migration failed; old container could not restart: %w", cause)
		}
		return cause
	}
	if _, err := runner.Run(ctx, "docker", "stop", backup); err != nil {
		return rollback(fmt.Errorf("could not stop old web UI: %w", err), false)
	}
	previousState := installed
	manifest.Labels = map[string]string{webUIMigrationLabel: "1"}
	newID, err := Install(ctx, runner, manifest, installed.HostPort, dataDir)
	if err != nil {
		partial, exists, inspectErr := inspectWebUI(ctx, runner, name)
		if inspectErr != nil {
			return fmt.Errorf("web UI migration failed; manual recovery needed: %w", err)
		}
		if exists && !webUIMigrationCreated(partial) {
			return fmt.Errorf("web UI migration failed; manual recovery needed: %w", err)
		}
		return rollback(err, exists)
	}
	if ContainerStatus(ctx, runner, webUIName) != "running" {
		return rollback(fmt.Errorf("replacement web UI did not start"), true)
	}
	installed.ContainerID = newID
	state.Set(installed)
	if err := state.Save(); err != nil {
		state.Set(previousState)
		return rollback(fmt.Errorf("could not save web UI migration: %w", err), true)
	}
	if _, err := runner.Run(ctx, "docker", "rm", "-f", backup); err != nil {
		return fmt.Errorf("web UI migrated; old container needs manual cleanup: %w", err)
	}
	return nil
}
