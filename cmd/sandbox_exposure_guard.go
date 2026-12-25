package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/compose"
	"github.com/aceteam-ai/citadel-cli/services"
	"gopkg.in/yaml.v3"
)

// strictExposedManifestServices checks every manifest service. Unknown input
// refuses sandbox dispatch instead of inheriting doctor's best-effort defaults.
func strictExposedManifestServices(manifest *CitadelManifest, configDir string) ([]string, error) {
	if manifest == nil {
		return nil, fmt.Errorf("node manifest is missing")
	}
	var exposed []string
	for _, s := range manifest.Services {
		addr, err := services.ResolveBindAddr(s.Bind)
		if err != nil {
			return nil, fmt.Errorf("service %s: %w", s.Name, err)
		}
		content, path, err := sandboxComposeContent(s, configDir)
		if err != nil {
			return nil, err
		}
		if content == "" {
			continue
		}
		env := map[string]string{}
		allowedBindKey := ""
		if key, ok := services.BindEnvVarName(s.Name); ok {
			allowedBindKey = key
			if addr != "" {
				env[key] = addr
			} else if v, ok := os.LookupEnv(key); ok {
				env[key] = v
			}
		}
		unsafe, err := strictComposeHostExposure(content, env, path, allowedBindKey)
		if err != nil {
			return nil, fmt.Errorf("service %s: %w", s.Name, err)
		}
		if unsafe {
			exposed = append(exposed, s.Name)
		}
	}
	return exposed, nil
}

func sandboxComposeContent(s Service, configDir string) (string, string, error) {
	if s.ComposeFile == "" {
		if strings.EqualFold(s.Type, "native") {
			return "", "", fmt.Errorf("service %s is native and its host bind cannot be verified", s.Name)
		}
		if embedded, ok := services.ServiceMap[s.Name]; ok {
			path := filepath.Join(configDir, "services", s.Name+".yml")
			if data, err := os.ReadFile(path); err == nil {
				return string(data), path, nil
			} else if !os.IsNotExist(err) {
				return "", "", fmt.Errorf("service %s compose file: %w", s.Name, err)
			}
			return embedded, "", nil
		}
		return "", "", fmt.Errorf("service %s has no compose_file", s.Name)
	}
	if filepath.IsAbs(s.ComposeFile) || strings.HasPrefix(filepath.Clean(s.ComposeFile), "..") {
		return "", "", fmt.Errorf("service %s has an invalid compose_file path", s.Name)
	}
	path := filepath.Join(configDir, s.ComposeFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", fmt.Errorf("service %s compose_file: %w", s.Name, err)
	}
	return string(data), path, nil
}

// Unknown network and port forms are errors, including unsupported variable
// interpolation. Long-form ports publish to all interfaces without host_ip.
func strictComposeHostExposure(content string, env map[string]string, path, allowedBindKey string) (bool, error) {
	var doc struct {
		Services map[string]struct {
			NetworkMode string      `yaml:"network_mode"`
			Ports       []yaml.Node `yaml:"ports"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		return false, fmt.Errorf("invalid compose YAML: %w", err)
	}
	if len(doc.Services) == 0 {
		return false, fmt.Errorf("compose file declares no services")
	}
	unsafe := false
	for _, svc := range doc.Services {
		switch svc.NetworkMode {
		case "", "bridge", "none":
		case "host":
			unsafe = true
		default:
			return false, fmt.Errorf("unrecognized network_mode %q", svc.NetworkMode)
		}
		for _, port := range svc.Ports {
			bind := ""
			switch port.Kind {
			case yaml.ScalarNode:
				if !validSandboxShortPort(port.Value) {
					return false, fmt.Errorf("unrecognized short-form port syntax")
				}
				// Only known bind variables with an explicit manifest or process value
				// can be resolved here. Other interpolations remain unknown.
				if strings.Contains(port.Value, "${") {
					known := allowedBindKey != "" && strings.Contains(port.Value, "${"+allowedBindKey)
					if !known {
						return false, fmt.Errorf("unresolved port interpolation")
					}
				}
				var published bool
				bind, published = services.ResolvePortSpecBind(port.Value, env)
				if !published {
					// Compose publishes a container-only port on a random host
					// port, using the wildcard host address.
					unsafe = true
					continue
				}
			case yaml.MappingNode:
				var long struct {
					HostIP string `yaml:"host_ip"`
					Target string `yaml:"target"`
				}
				if err := port.Decode(&long); err != nil || long.Target == "" {
					return false, fmt.Errorf("invalid long-form port")
				}
				for i := 0; i < len(port.Content); i += 2 {
					switch port.Content[i].Value {
					case "host_ip", "target", "published", "protocol", "mode", "app_protocol", "name":
					default:
						return false, fmt.Errorf("unrecognized long-form port field")
					}
				}
				bind = long.HostIP
				if strings.Contains(bind, "$") {
					return false, fmt.Errorf("unresolved long-form host_ip")
				}
			default:
				return false, fmt.Errorf("unrecognized port syntax")
			}
			if !services.IsLoopbackBindAddr(bind) {
				unsafe = true
			}
		}
	}
	// Compose may load a project .env or a sibling --env-file. Their values
	// could override interpolated bind defaults, so ambiguous files refuse.
	if strings.Contains(content, "${") && path != "" {
		for _, envPath := range []string{filepath.Join(filepath.Dir(path), ".env"), compose.SiblingEnvPath(path)} {
			if _, err := os.Stat(envPath); err == nil {
				return false, fmt.Errorf("compose env file makes interpolation ambiguous")
			} else if !os.IsNotExist(err) {
				return false, fmt.Errorf("cannot inspect compose env file: %w", err)
			}
		}
	}
	return unsafe, nil
}

// Count separators outside Compose interpolation. More than three fields is
// not a short port publish form whose host address we can prove.
func validSandboxShortPort(spec string) bool {
	separators, expansion := 0, false
	for i := 0; i < len(spec); i++ {
		if i+1 < len(spec) && spec[i] == '$' && spec[i+1] == '{' {
			expansion = true
			i++
			continue
		}
		if expansion && spec[i] == '}' {
			expansion = false
			continue
		}
		if !expansion && spec[i] == ':' {
			separators++
		}
	}
	return !expansion && separators <= 2 && strings.TrimSpace(spec) != ""
}

// The selected runtime is authoritative even when containers are absent from
// the manifest. Any list or inspect failure is an unknown exposure.
func runningHostExposures(ctx context.Context, engine string) ([]string, error) {
	if engine == "" {
		return nil, fmt.Errorf("container runtime is not selected")
	}
	ids, err := exec.CommandContext(ctx, engine, "ps", "-q").Output()
	if err != nil {
		return nil, fmt.Errorf("cannot list running containers: %w", err)
	}
	var exposed []string
	for _, id := range strings.Fields(string(ids)) {
		out, err := exec.CommandContext(ctx, engine, "inspect", id).Output()
		if err != nil {
			return nil, fmt.Errorf("cannot inspect running container: %w", err)
		}
		unsafe, err := inspectHostExposure(out)
		if err != nil {
			return nil, err
		}
		if unsafe {
			exposed = append(exposed, "running container")
		}
	}
	return exposed, nil
}

func inspectHostExposure(raw []byte) (bool, error) {
	var containers []struct {
		State struct {
			Running *bool `json:"Running"`
		} `json:"State"`
		HostConfig struct {
			NetworkMode *string `json:"NetworkMode"`
		} `json:"HostConfig"`
		NetworkSettings struct {
			Ports *map[string][]struct {
				HostIP   string `json:"HostIp"`
				HostPort string `json:"HostPort"`
			} `json:"Ports"`
		} `json:"NetworkSettings"`
	}
	if err := json.Unmarshal(raw, &containers); err != nil || len(containers) != 1 {
		return false, fmt.Errorf("invalid container inspection result")
	}
	c := containers[0]
	if c.State.Running == nil || !*c.State.Running || c.HostConfig.NetworkMode == nil {
		return false, fmt.Errorf("incomplete running container inspection")
	}
	if *c.HostConfig.NetworkMode == "host" {
		return true, nil
	}
	if c.NetworkSettings.Ports == nil {
		return false, fmt.Errorf("incomplete running container inspection")
	}
	for _, bindings := range *c.NetworkSettings.Ports {
		for _, b := range bindings {
			if b.HostPort == "" {
				return false, fmt.Errorf("incomplete published port binding")
			}
			if !services.IsLoopbackBindAddr(b.HostIP) {
				return true, nil
			}
		}
	}
	return false, nil
}
