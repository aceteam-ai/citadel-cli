package cmd

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"gopkg.in/yaml.v3"
)

const workspaceModuleName = "gpu-workspace"

var workspaceImagePattern = regexp.MustCompile(`^ghcr\.io/aceteam-ai/gpu-workspace@sha256:[a-f0-9]{64}$`)
var workspaceCPUPattern = regexp.MustCompile(`^[1-9][0-9]*(?:\.[0-9]+)?$`)
var workspaceMemoryPattern = regexp.MustCompile(`^[1-9][0-9]*(?:[mMgG])$`)
var workspaceVolumePattern = regexp.MustCompile(`^citadel-gpu-workspace-[a-f0-9]{16}$`)

func isWorkspaceName(name string) bool {
	return strings.EqualFold(strings.TrimSpace(name), workspaceModuleName)
}

func refuseDirectWorkspaceInstall(source string, manifest *catalog.ServiceManifest) error {
	if isWorkspaceName(source) || (manifest != nil && isWorkspaceName(manifest.Name)) {
		return fmt.Errorf("gpu-workspace requires a desired-state assignment")
	}
	return nil
}

// workspaceCompose constructs the complete workspace service rather than
// layering restrictions onto catalog compose. A compose merge could retain a
// catalog host mount, capability, or network declaration.
func workspaceCompose(catalogCompose []byte, config map[string]string, rt catalog.ContainerRuntime, volume string, disk workspaceDisk) ([]byte, error) {
	return workspaceComposeWithProxy(catalogCompose, config, rt, volume, disk, nil)
}

// workspaceProxyMount is supplied only by the node-owned guard lifecycle.
// A desired-state row cannot supply any of these host paths.
type workspaceProxyMount struct {
	directory string
	binary    string
	canaryURL string
}

func workspaceComposeWithProxy(catalogCompose []byte, config map[string]string, rt catalog.ContainerRuntime, volume string, disk workspaceDisk, proxy *workspaceProxyMount) ([]byte, error) {
	if !workspaceVolumePattern.MatchString(volume) {
		return nil, fmt.Errorf("invalid workspace volume name")
	}
	if err := disk.validate(); err != nil {
		return nil, err
	}
	image, err := workspaceCatalogImage(catalogCompose)
	if err != nil {
		return nil, err
	}

	cpus := "8"
	memory := "16g"
	pids := 512
	if value := config["WORKSPACE_CPUS"]; value != "" {
		parsed, err := strconv.ParseFloat(value, 64)
		if !workspaceCPUPattern.MatchString(value) || err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) || parsed < 1 || parsed > 64 {
			return nil, fmt.Errorf("invalid WORKSPACE_CPUS")
		}
		cpus = strconv.FormatFloat(parsed, 'f', -1, 64)
	}
	if value := config["WORKSPACE_MEMORY"]; value != "" {
		if !workspaceMemoryPattern.MatchString(value) {
			return nil, fmt.Errorf("invalid WORKSPACE_MEMORY")
		}
		amount, err := strconv.ParseUint(value[:len(value)-1], 10, 32)
		if err != nil || (strings.EqualFold(value[len(value)-1:], "g") && amount > 256) ||
			(strings.EqualFold(value[len(value)-1:], "m") && (amount < 512 || amount > 262144)) {
			return nil, fmt.Errorf("invalid WORKSPACE_MEMORY")
		}
		memory = strings.ToLower(value)
	}
	if value := config["WORKSPACE_PIDS"]; value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 32 || parsed > 4096 {
			return nil, fmt.Errorf("invalid WORKSPACE_PIDS")
		}
		pids = parsed
	}
	egress := config["WORKSPACE_EGRESS"]
	if egress != "" && egress != "none" && egress != "public" {
		return nil, fmt.Errorf("invalid WORKSPACE_EGRESS")
	}
	if egress == "public" && (proxy == nil || !filepath.IsAbs(proxy.directory) || !filepath.IsAbs(proxy.binary) || proxy.canaryURL == "") {
		return nil, fmt.Errorf("WORKSPACE_EGRESS requires a node-owned guard")
	}
	if egress != "public" && proxy != nil {
		return nil, fmt.Errorf("workspace proxy is unavailable with no network")
	}

	securityOpt := []string{"no-new-privileges:true"}
	volumeSpec := map[string]any{}
	if !disk.uncapped {
		securityOpt = append(securityOpt, "seccomp="+disk.seccompProfile)
		volumeSpec = map[string]any{"driver": "local", "driver_opts": workspaceVolumeOptions(rt, disk.limitBytes)}
	}
	service := map[string]any{
		"image":        image,
		"cap_drop":     []string{"ALL"},
		"security_opt": securityOpt,
		"read_only":    true,
		"tmpfs":        []string{"/tmp:rw,nosuid,nodev"},
		"pids_limit":   pids,
		"mem_limit":    memory,
		"cpus":         cpus,
		"network_mode": "none",
		"volumes":      []string{volume + ":/workspace"},
	}
	if rt.IsPodman() {
		service["devices"] = []string{"nvidia.com/gpu=0"}
	} else {
		service["deploy"] = map[string]any{"resources": map[string]any{"reservations": map[string]any{
			"devices": []map[string]any{{"driver": "nvidia", "count": 1, "capabilities": []string{"gpu"}}},
		}}}
	}
	services := map[string]any{workspaceModuleName: service}
	if proxy != nil {
		service["environment"] = map[string]string{
			"HTTP_PROXY": "http://127.0.0.1:3128", "HTTPS_PROXY": "http://127.0.0.1:3128",
			"ALL_PROXY": "http://127.0.0.1:3128", "NO_PROXY": "localhost,127.0.0.1,::1",
		}
		helper := map[string]any{
			"image": image, "network_mode": "service:" + workspaceModuleName,
			"depends_on": []string{workspaceModuleName},
			"entrypoint": []string{"/run/citadel", "workspace-proxy-shim", "/run/workspace/egress.sock", proxy.canaryURL},
			"user":       fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
			"volumes":    []string{proxy.directory + ":/run/workspace:ro", proxy.binary + ":/run/citadel:ro"},
			"cap_drop":   []string{"ALL"}, "security_opt": []string{"no-new-privileges:true"},
			"read_only": true,
		}
		if rt.IsPodman() {
			helper["userns_mode"] = "keep-id"
		}
		services["workspace-proxy"] = helper
	}
	return yaml.Marshal(map[string]any{
		"services": services,
		"volumes":  map[string]any{volume: volumeSpec},
	})
}

func workspaceCatalogImage(catalogCompose []byte) (string, error) {
	var source struct {
		Services map[string]struct {
			Image string `yaml:"image"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(catalogCompose, &source); err != nil {
		return "", fmt.Errorf("parse workspace catalog compose: %w", err)
	}
	if len(source.Services) != 1 {
		return "", fmt.Errorf("workspace catalog compose must contain exactly one service")
	}
	var image string
	for _, service := range source.Services {
		image = service.Image
	}
	if !workspaceImagePattern.MatchString(image) {
		return "", fmt.Errorf("workspace image must be a digest-pinned allowlisted image")
	}
	return image, nil
}

func newWorkspaceVolumeName() (string, error) {
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", fmt.Errorf("create workspace volume identity: %w", err)
	}
	return "citadel-gpu-workspace-" + hex.EncodeToString(suffix[:]), nil
}

// workspaceComposeFile materializes a short-lived source for the normal module
// installer, which copies it into the durable services directory. The caller
// removes the source after InstallFromManifest returns.
func workspaceComposeFile(sourcePath string, config map[string]string, rt catalog.ContainerRuntime, decide func(limitBytes uint64) (workspaceDisk, error)) (string, error) {
	source, err := os.ReadFile(sourcePath)
	if err != nil {
		return "", fmt.Errorf("read workspace catalog compose: %w", err)
	}
	// Check the image before decide, which asks the engine about its storage.
	if _, err := workspaceCatalogImage(source); err != nil {
		return "", err
	}
	limit, err := workspaceDiskLimit(config)
	if err != nil {
		return "", err
	}
	disk, err := decide(limit)
	if err != nil {
		return "", err
	}
	volume, err := newWorkspaceVolumeName()
	if err != nil {
		return "", err
	}
	data, err := workspaceCompose(source, config, rt, volume, disk)
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", "citadel-workspace-*")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "compose.yml")
	if err := os.WriteFile(path, data, 0600); err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return path, nil
}
