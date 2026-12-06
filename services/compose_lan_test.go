package services

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// composeFileNames are the filenames Compose itself discovers in a module
// directory. Templates under compose/ also use variant names such as
// llamacpp.darwin.yml, so every YAML there is scanned as well.
var composeFileNames = map[string]bool{
	"compose.yml":         true,
	"compose.yaml":        true,
	"docker-compose.yml":  true,
	"docker-compose.yaml": true,
}

// isScannedComposeFile reports whether path (relative to the scanned root) is a
// catalog Compose template or a module Compose file, whether it sits directly
// in a module directory or in a module subdirectory outside compose/.
func isScannedComposeFile(path string) bool {
	name := filepath.Base(path)
	if composeFileNames[name] {
		return true
	}
	slash := filepath.ToSlash(path)
	return strings.HasPrefix(slash, "compose/") &&
		(strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml"))
}

// splitLANPortFields is splitComposePortFields plus bracketed IPv6 addresses:
// an address such as [::] or [::1] must stay one field so the scan can tell the
// all-interface address from loopback. The production resolver is deliberately
// left unchanged; this is only the LAN scan's stricter parser.
func splitLANPortFields(spec string) []string {
	var fields []string
	var cur strings.Builder
	for i := 0; i < len(spec); {
		switch {
		case spec[i] == '$' && i+1 < len(spec) && spec[i+1] == '{':
			end := strings.IndexByte(spec[i:], '}')
			if end < 0 {
				cur.WriteString(spec[i:])
				return append(fields, cur.String())
			}
			cur.WriteString(spec[i : i+end+1])
			i += end + 1
		case spec[i] == '[':
			end := strings.IndexByte(spec[i:], ']')
			if end < 0 {
				cur.WriteString(spec[i:])
				return append(fields, cur.String())
			}
			cur.WriteString(spec[i : i+end+1])
			i += end + 1
		case spec[i] == ':':
			fields = append(fields, cur.String())
			cur.Reset()
			i++
		default:
			cur.WriteByte(spec[i])
			i++
		}
	}
	return append(fields, cur.String())
}

func isLoopbackComposeAddr(tok string) bool {
	tok = strings.TrimSpace(tok)
	if len(tok) >= 2 && strings.HasPrefix(tok, "[") && strings.HasSuffix(tok, "]") {
		tok = tok[1 : len(tok)-1]
	}
	return IsLoopbackBindAddr(tok)
}

// composeBindIsLoopback proves that a bind field defaults to loopback. A
// ${VAR:-127.0.0.1} default only proves it when VAR is the registered
// serviceBindEnv name for THIS service; an unrelated variable must not smuggle
// a loopback default past the scan.
func composeBindIsLoopback(tok, service string) bool {
	tok = strings.TrimSpace(tok)
	if !strings.HasPrefix(tok, "${") || !strings.HasSuffix(tok, "}") {
		return isLoopbackComposeAddr(tok)
	}
	inner := tok[2 : len(tok)-1]
	name := inner
	def := ""
	hasDefault := false
	if i := strings.IndexByte(inner, ':'); i >= 0 {
		name = inner[:i]
		if strings.HasPrefix(inner[i:], ":-") {
			def = inner[i+2:]
			hasDefault = true
		}
	}
	if !hasDefault || !isLoopbackComposeAddr(def) {
		return false
	}
	want, ok := serviceBindEnv[service]
	return ok && name == want
}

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
		// Only network_mode: host is host networking. A declared external
		// network merely NAMED host is not; it must not need an allowlist row.
		if resolveComposeToken(service.NetworkMode, nil) == "host" {
			risks = append(risks, serviceName+"|network_mode:host")
		}
		for _, port := range service.Ports {
			switch value := port.(type) {
			case string, int:
				spec := fmt.Sprint(value)
				fields := splitLANPortFields(spec)
				if len(fields) < 3 || !composeBindIsLoopback(fields[0], serviceName) {
					risks = append(risks, serviceName+"|short:"+spec)
				}
			case map[string]any:
				// Long syntax also publishes without a host_ip, including when
				// only target is specified and Compose chooses the host port.
				bind := ""
				if rawBind, ok := value["host_ip"]; ok && rawBind != nil {
					bind = fmt.Sprint(rawBind)
				}
				if !composeBindIsLoopback(bind, serviceName) {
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

// loadComposeLANAllowlist parses path|service|entry|reason rows.
func loadComposeLANAllowlist(raw []byte) (map[string]string, error) {
	allow := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "|", 4)
		if len(parts) != 4 {
			return nil, fmt.Errorf("invalid allowlist entry %q", line)
		}
		for i := range parts {
			parts[i] = strings.TrimSpace(parts[i])
			if parts[i] == "" {
				return nil, fmt.Errorf("invalid allowlist entry %q", line)
			}
		}
		if filepath.IsAbs(parts[0]) || strings.Contains(parts[0], "..") {
			return nil, fmt.Errorf("invalid allowlist path %q", parts[0])
		}
		key := strings.Join(parts[:3], "|")
		if _, exists := allow[key]; exists {
			return nil, fmt.Errorf("duplicate allowlist entry %q", key)
		}
		allow[key] = parts[3]
	}
	return allow, nil
}

// discoverComposeFiles returns every supported Compose file under root, as
// slash-separated paths relative to root.
func discoverComposeFiles(root string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !isScannedComposeFile(rel) {
			return nil
		}
		files = append(files, rel)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	return files, nil
}

// scanComposeLAN returns every unallowlisted host publish and stale allowlist
// row for the Compose files under root.
func scanComposeLAN(root string, allow map[string]string) ([]string, error) {
	files, err := discoverComposeFiles(root)
	if err != nil {
		return nil, err
	}
	remaining := make(map[string]string, len(allow))
	for key, reason := range allow {
		remaining[key] = reason
	}
	var findings []string
	for _, rel := range files {
		content, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			return nil, err
		}
		risks, err := composeLANRisks(content)
		if err != nil {
			findings = append(findings, fmt.Sprintf("%s is not a supported compose template: %v", rel, err))
			continue
		}
		for _, risk := range risks {
			key := rel + "|" + risk
			if remaining[key] == "" {
				findings = append(findings, fmt.Sprintf("%s publishes without a loopback host IP or allowlist reason", key))
			}
			delete(remaining, key)
		}
	}
	stale := make([]string, 0, len(remaining))
	for key := range remaining {
		stale = append(stale, key)
	}
	sort.Strings(stale)
	for _, key := range stale {
		findings = append(findings, "stale allowlist entry "+key)
	}
	return findings, nil
}

// TestComposeHostPublishesAreLoopback scans catalog reference templates and
// every module Compose file. Each intentional LAN publish needs its own reason.
func TestComposeHostPublishesAreLoopback(t *testing.T) {
	raw, err := os.ReadFile("compose/lan-publish-allowlist.txt")
	if err != nil {
		t.Fatal(err)
	}
	allow, err := loadComposeLANAllowlist(raw)
	if err != nil {
		t.Fatal(err)
	}
	findings, err := scanComposeLAN(".", allow)
	if err != nil {
		t.Fatal(err)
	}
	for _, finding := range findings {
		t.Error(finding)
	}
}

func TestComposeLANScanRejectsImplicitHostPublishes(t *testing.T) {
	cases := []struct {
		name    string
		service string
		entry   string
		bad     bool
	}{
		{"container port string", "app", `"9999"`, true},
		{"container port integer", "app", `9999`, true},
		{"host port without IP", "app", `"9999:80"`, true},
		{"host port range without IP", "app", `"9999-10000:80-81"`, true},
		{"all IPv4 interfaces", "app", `"0.0.0.0:9999:80"`, true},
		{"all IPv6 interfaces", "app", `"[::]:9999:80"`, true},
		{"long form without IP", "app", `{target: 80, published: 9999}`, true},
		{"long form target only", "app", `{target: 80}`, true},
		{"long form port range without IP", "app", `{target: 80-81, published: 9999-10000}`, true},
		{"long form all IPv4 interfaces", "app", `{target: 80, published: 9999, host_ip: 0.0.0.0}`, true},
		{"long form all IPv6 interfaces", "app", `{target: 80, published: 9999, host_ip: "::"}`, true},
		{"loopback IP with no host port", "app", `"127.0.0.1:80"`, true},
		{"loopback short", "app", `"127.0.0.1:9999:80"`, false},
		{"loopback short port range", "app", `"127.0.0.1:9999-10000:80-81"`, false},
		{"loopback IPv6 short", "app", `"[::1]:9999:80"`, false},
		{"loopback long", "app", `{target: 80, published: 9999, host_ip: 127.0.0.1}`, false},
		{"loopback IPv6 long", "app", `{target: 80, published: 9999, host_ip: "::1"}`, false},
		{"registered bind default short", "vllm", `"${CITADEL_VLLM_BIND:-127.0.0.1}:9999:8000"`, false},
		{"registered bind default long", "vllm", `{target: 8000, published: 9999, host_ip: "${CITADEL_VLLM_BIND:-127.0.0.1}"}`, false},
		{"registered bind for another service", "vllm", `"${CITADEL_LLAMACPP_BIND:-127.0.0.1}:9999:8000"`, true},
		{"unregistered service bind name", "app", `"${CITADEL_VLLM_BIND:-127.0.0.1}:9999:80"`, true},
		{"unrelated variable with loopback default", "vllm", `"${UNRELATED_BIND:-127.0.0.1}:9999:8000"`, true},
		{"registered bind with all-interface default", "vllm", `"${CITADEL_VLLM_BIND:-0.0.0.0}:9999:8000"`, true},
		{"registered bind without a default", "vllm", `"${CITADEL_VLLM_BIND:?set CITADEL_VLLM_BIND}:9999:8000"`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			content := []byte("services:\n  " + tc.service + ":\n    ports:\n      - " + tc.entry + "\n")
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

func TestComposeLANScanDistinguishesExternalHostNetwork(t *testing.T) {
	content := []byte(`
networks:
  host:
    external: true
services:
  app:
    networks:
      - host
    ports:
      - "127.0.0.1:9999:80"
`)
	risks, err := composeLANRisks(content)
	if err != nil {
		t.Fatal(err)
	}
	if len(risks) != 0 {
		t.Fatalf("a network merely named host must not be treated as host networking: %v", risks)
	}

	risks, err = composeLANRisks([]byte("services:\n  app:\n    network_mode: host\n"))
	if err != nil || len(risks) != 1 || risks[0] != "app|network_mode:host" {
		t.Fatalf("actual host networking risks = %v, err = %v", risks, err)
	}
}

func TestComposeLANScanFileDiscovery(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"compose.yml", true},
		{"compose.yaml", true},
		{"docker-compose.yml", true},
		{"docker-compose.yaml", true},
		{"compose/vllm.yml", true},
		{"compose/vllm.yaml", true},
		{"compose/nested/engine.yml", true},
		{"hermes-service/compose.yml", true},
		{"hermes-service/compose.yaml", true},
		{"hermes-service/docker-compose.yml", true},
		{"hermes-service/docker-compose.yaml", true},
		{"hermes-service/nested/compose.yaml", true},
		{"hermes-service/README.md", false},
		{"hermes-service/other.yml", false},
		{"compose.json", false},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			if got := isScannedComposeFile(tc.path); got != tc.want {
				t.Fatalf("isScannedComposeFile(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

func TestComposeLANScanVisitsModuleComposeFiles(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	risky := func(port string) string {
		return "services:\n  app:\n    ports:\n      - \"0.0.0.0:" + port + ":80\"\n"
	}
	want := []string{
		"compose/engine.yaml",
		"module-a/compose.yml",
		"module-b/compose.yaml",
		"module-c/docker-compose.yml",
		"module-d/docker-compose.yaml",
	}
	write(want[0], risky("9000"))
	write(want[1], risky("9001"))
	write(want[2], risky("9002"))
	write(want[3], risky("9003"))
	write(want[4], risky("9004"))
	// Variants Compose does not discover in a module directory must not create
	// scan findings of their own.
	write("module-a/other.yml", risky("9005"))
	write("module-a/compose.json", risky("9006"))

	findings, err := scanComposeLAN(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != len(want) {
		t.Fatalf("findings = %v, want one per scanned file %v", findings, want)
	}
	for i, rel := range want {
		if !strings.Contains(findings[i], rel+"|") {
			t.Errorf("findings[%d] = %q, want path %q", i, findings[i], rel)
		}
	}
	for _, finding := range findings {
		if strings.Contains(finding, "other.yml") || strings.Contains(finding, "compose.json") {
			t.Errorf("unsupported Compose filename was scanned: %q", finding)
		}
	}
}

func TestComposeLANScanRejectsStaleAllowlistRows(t *testing.T) {
	root := t.TempDir()
	module := filepath.Join(root, "module")
	if err := os.MkdirAll(module, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(module, "compose.yaml"),
		[]byte("services:\n  app:\n    ports:\n      - \"0.0.0.0:9999:80\"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	allow := map[string]string{
		"module/compose.yaml|app|short:0.0.0.0:9999:80": "reviewed test publish",
		"module/compose.yaml|app|short:9998:80":         "removed port",
		"gone/compose.yml|app|network_mode:host":        "removed file",
	}
	findings, err := scanComposeLAN(root, allow)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"stale allowlist entry module/compose.yaml|app|short:9998:80",
		"stale allowlist entry gone/compose.yml|app|network_mode:host",
	}
	if len(findings) != len(want) {
		t.Fatalf("findings = %v, want %v", findings, want)
	}
	for _, stale := range want {
		found := false
		for _, finding := range findings {
			if finding == stale {
				found = true
			}
		}
		if !found {
			t.Errorf("missing finding %q in %v", stale, findings)
		}
	}
}
