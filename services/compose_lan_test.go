package services

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// composeLANRisks is intentionally stricter than ResolvePortSpecBind: Compose
// publishes a bare container port on a random host port on all interfaces.
func composeLANRisks(content []byte) ([]string, error) {
	var doc struct {
		Services map[string]struct {
			NetworkMode string `yaml:"network_mode"`
			Ports       []any  `yaml:"ports"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return nil, err
	}
	if len(doc.Services) == 0 {
		return nil, fmt.Errorf("no services")
	}
	var risks []string
	for serviceName, service := range doc.Services {
		if resolveComposeToken(service.NetworkMode, nil) == "host" {
			risks = append(risks, serviceName+"|network_mode:host")
		}
		for _, port := range service.Ports {
			switch value := port.(type) {
			case string, int:
				spec := fmt.Sprint(value)
				fields := splitComposePortFields(spec)
				if len(fields) < 3 || !IsLoopbackBindAddr(resolveComposeToken(fields[0], nil)) {
					risks = append(risks, serviceName+"|short:"+spec)
				}
			case map[string]any:
				// Long syntax also publishes without a host_ip, including when
				// only target is specified and Compose chooses the host port.
				bind, _ := value["host_ip"].(string)
				if !IsLoopbackBindAddr(resolveComposeToken(bind, nil)) {
					key := fmt.Sprintf("long:target=%v,published=%v,protocol=%v", value["target"], value["published"], value["protocol"])
					risks = append(risks, serviceName+"|"+key)
				}
			default:
				return nil, fmt.Errorf("%s has unsupported port entry %T", serviceName, port)
			}
		}
	}
	return risks, nil
}

// TestComposeHostPublishesAreLoopback scans catalog reference templates and
// every module Compose file. Each intentional LAN publish needs its own reason.
func TestComposeHostPublishesAreLoopback(t *testing.T) {
	raw, err := os.ReadFile("compose/lan-publish-allowlist.txt")
	if err != nil {
		t.Fatal(err)
	}
	allow := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "|", 4)
		if len(parts) != 4 {
			t.Fatalf("invalid allowlist entry %q", line)
		}
		for i := range parts {
			parts[i] = strings.TrimSpace(parts[i])
			if parts[i] == "" {
				t.Fatalf("invalid allowlist entry %q", line)
			}
		}
		if filepath.IsAbs(parts[0]) || strings.Contains(parts[0], "..") {
			t.Fatalf("invalid allowlist path %q", parts[0])
		}
		key := strings.Join(parts[:3], "|")
		if _, exists := allow[key]; exists {
			t.Fatalf("duplicate allowlist entry %q", key)
		}
		allow[key] = parts[3]
	}
	err = filepath.WalkDir(".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		name := entry.Name()
		if name != "compose.yml" && name != "compose.yaml" &&
			!(strings.HasPrefix(path, "compose"+string(filepath.Separator)) &&
				(strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml"))) {
			return nil
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		risks, err := composeLANRisks(content)
		if err != nil {
			t.Errorf("%s is not a supported compose template: %v", path, err)
			return nil
		}
		for _, risk := range risks {
			key := filepath.ToSlash(path) + "|" + risk
			if allow[key] == "" {
				t.Errorf("%s publishes without a loopback host IP or allowlist reason", key)
			}
			delete(allow, key)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for key := range allow {
		t.Errorf("stale allowlist entry %s", key)
	}
}

func TestComposeLANScanRejectsImplicitHostPublishes(t *testing.T) {
	cases := []struct {
		name  string
		entry string
		bad   bool
	}{
		{"container port string", `"9999"`, true},
		{"container port integer", `9999`, true},
		{"host port without IP", `"9999:80"`, true},
		{"all IPv4 interfaces", `"0.0.0.0:9999:80"`, true},
		{"all IPv6 interfaces", `"[::]:9999:80"`, true},
		{"long form without IP", `{target: 80, published: 9999}`, true},
		{"long form all interfaces", `{target: 80, published: 9999, host_ip: 0.0.0.0}`, true},
		{"loopback short", `"127.0.0.1:9999:80"`, false},
		{"loopback long", `{target: 80, published: 9999, host_ip: 127.0.0.1}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			content := []byte("services:\n  app:\n    ports:\n      - " + tc.entry + "\n")
			risks, err := composeLANRisks(content)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(risks) != 0; got != tc.bad {
				t.Fatalf("risks = %v, want bad=%v", risks, tc.bad)
			}
		})
	}
	risks, err := composeLANRisks([]byte("services:\n  app:\n    network_mode: host\n"))
	if err != nil || len(risks) != 1 || risks[0] != "app|network_mode:host" {
		t.Fatalf("host networking risks = %v, err = %v", risks, err)
	}
}
