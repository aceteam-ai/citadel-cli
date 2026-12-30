package computeruse

import (
	"errors"
	"net/netip"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

const (
	testModelCred = "sk-cu-0123456789abcdef0123"
	testCtlCred   = "cu-ctl-0123456789abcdef0123"
	realToken     = "REAL-CONTROLLER-TOKEN-SENTINEL"
)

func testRender() RenderInput {
	return RenderInput{Bridge: netip.MustParseAddr("172.30.0.1"), Port: 41234,
		ModelCred: testModelCred, ControllerCred: testCtlCred, Models: map[string]string{"default": "qwen3-vl:30b"}}
}

func TestRenderHoldsOnlyStandInsAndBrokerURLs(t *testing.T) {
	in := testRender()
	in.MaxModelRequests = 200
	out, err := RenderAgentConfig(in)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), realToken) {
		t.Fatal("a real token reached the config")
	}
	var got map[string]any
	if _, err := toml.Decode(string(out), &got); err != nil {
		t.Fatalf("not valid TOML: %v\n%s", err, out)
	}
	// Exactly the keys the upstream Settings accepts and nothing else (no mcp,
	// transfer, state_dir, ca_file, base_host).
	if keys := sortedKeys(got); strings.Join(keys, ",") != "limits,models,parser,services" {
		t.Fatalf("top-level keys %v", keys)
	}
	svc := got["services"].(map[string]any)
	if strings.Join(sortedKeys(svc), ",") != "auth_token,browser_url,computer_use_url,terminal_use_url" {
		t.Fatalf("service keys %v", sortedKeys(svc))
	}
	for k, want := range map[string]string{
		"computer_use_url": "http://172.30.0.1:41234/computer", "browser_url": "http://172.30.0.1:41234/browser",
		"terminal_use_url": "http://172.30.0.1:41234/terminal", "auth_token": testCtlCred,
	} {
		if svc[k] != want {
			t.Errorf("services.%s = %v, want %s", k, svc[k], want)
		}
	}
	m := got["models"].(map[string]any)["default"].(map[string]any)
	if strings.Join(sortedKeys(m), ",") != "api_key,base_url,max_output_tokens,model" ||
		m["base_url"] != "http://172.30.0.1:41234/v1" || m["api_key"] != testModelCred || m["model"] != "qwen3-vl:30b" ||
		m["max_output_tokens"] != int64(DefaultMaxOutputTokens) {
		t.Fatalf("model entry %v", m)
	}
	if got["parser"].(map[string]any)["enabled"] != false {
		t.Fatal("parser must be explicitly off")
	}
	// Every URL in the file names the bridge address, nothing else.
	for _, line := range strings.Split(string(out), "\n") {
		if i := strings.Index(line, "http"); i >= 0 && !strings.Contains(line, "http://172.30.0.1:41234/") {
			t.Errorf("URL off the broker: %s", line)
		}
	}
}

func TestRenderPerRoleModelsNeedEveryRole(t *testing.T) {
	in := testRender()
	in.Models = map[string]string{"planner": "big", "computer_use": "small"}
	if _, err := RenderAgentConfig(in); !errors.Is(err, ErrRunSpec) {
		t.Fatalf("missing roles accepted: %v", err)
	}
	in.Models = map[string]string{"planner": "big", "computer_use": "small", "browser_use": "small", "terminal_use": "small", "vision": "small"}
	out, err := RenderAgentConfig(in)
	if err != nil || strings.Contains(string(out), "[models.default]") {
		t.Fatalf("per-role render: %v\n%s", err, out)
	}
}

func TestRenderRefusals(t *testing.T) {
	for name, mut := range map[string]func(*RenderInput){
		"public bridge":  func(i *RenderInput) { i.Bridge = netip.MustParseAddr("8.8.8.8") },
		"loopback":       func(i *RenderInput) { i.Bridge = netip.MustParseAddr("127.0.0.1") },
		"zero bridge":    func(i *RenderInput) { i.Bridge = netip.Addr{} },
		"port":           func(i *RenderInput) { i.Port = 0 },
		"model cred":     func(i *RenderInput) { i.ModelCred = "short" },
		"controller key": func(i *RenderInput) { i.ControllerCred = "has space and quote\" 123456" },
		"unknown role":   func(i *RenderInput) { i.Models = map[string]string{"default": "m", "admin": "m"} },
		"quote in model": func(i *RenderInput) { i.Models = map[string]string{"default": `m"\nbase_url = "http://evil`} },
		"neg tokens":     func(i *RenderInput) { i.MaxOutputTokens = -1 },
	} {
		in := testRender()
		mut(&in)
		if _, err := RenderAgentConfig(in); !errors.Is(err, ErrRunSpec) {
			t.Errorf("%s accepted: %v", name, err)
		}
	}
}

func sortedKeys(m map[string]any) []string {
	var k []string
	for key := range m {
		k = append(k, key)
	}
	for i := range k {
		for j := i + 1; j < len(k); j++ {
			if k[j] < k[i] {
				k[i], k[j] = k[j], k[i]
			}
		}
	}
	return k
}
