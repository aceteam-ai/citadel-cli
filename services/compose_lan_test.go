package services

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestComposeHostPublishesAreLoopback checks every template, including files not
// embedded in ServiceMap. Exceptions require an explicit filename and reason.
func TestComposeHostPublishesAreLoopback(t *testing.T) {
	const dir = "compose"
	raw, err := os.ReadFile(filepath.Join(dir, "lan-publish-allowlist.txt"))
	if err != nil {
		t.Fatal(err)
	}
	allow := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, reason, ok := strings.Cut(line, ":")
		name, reason = strings.TrimSpace(name), strings.TrimSpace(reason)
		if !ok || name == "" || reason == "" || filepath.Base(name) != name || filepath.Ext(name) != ".yml" {
			t.Fatalf("invalid allowlist entry %q", line)
		}
		if _, exists := allow[name]; exists {
			t.Fatalf("duplicate allowlist entry %q", name)
		}
		allow[name] = reason
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".yml" {
			continue
		}
		name := entry.Name()
		content, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Services map[string]struct {
				Ports []string `yaml:"ports"`
			} `yaml:"services"`
		}
		if err := yaml.Unmarshal(content, &doc); err != nil || len(doc.Services) == 0 {
			t.Errorf("%s is not a supported compose template: %v", name, err)
			continue
		}
		loopback, publishes := ComposePublishesLoopbackOnly(string(content), nil)
		if publishes && !loopback && allow[name] == "" {
			t.Errorf("%s publishes without a loopback host IP or allowlist reason", name)
		}
		delete(allow, name)
	}
	for _, name := range []string{"claudecode-service/compose.yml", "hermes-service/compose.yml"} {
		content, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		loopback, publishes := ComposePublishesLoopbackOnly(string(content), nil)
		if !publishes || !loopback {
			t.Errorf("%s must publish on loopback", name)
		}
	}
	for name := range allow {
		t.Errorf("allowlist entry %s does not name a compose template", name)
	}
}
