package computeruse

// The agent config file the upstream image reads. The key names are the ones
// NVIDIA/NOCA agent/src/noca_agent/config.py accepts at commit
// 0807956d52a0da2664259973ceb5d1e9122dd00f (Settings forbids unknown keys;
// agent/docs/configuration.md describes them). Nothing real can reach this file:
// RenderInput has no target, token, key or guest address, only the two per-run
// stand-in credentials and the broker's bridge address.

import (
	"bytes"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"

	"github.com/BurntSushi/toml"
)

// ConfigFileName is the file inside RunSpec.ConfigDir.
const ConfigFileName = "agent.toml"

// DefaultMaxOutputTokens is the conservative per-role reply cap: the gateway
// cuts a response at its 120 s write timeout (design section 5).
const DefaultMaxOutputTokens = 4096

// agentRoles are the upstream model roles; "default" is the shared fallback.
var agentRoles = []string{"planner", "computer_use", "browser_use", "terminal_use", "vision"}

var (
	credRe  = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)
	modelRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,255}$`)
)

// RenderInput is everything the config may hold.
type RenderInput struct {
	// Bridge and Port are where the broker listens (ListenBridge's address).
	Bridge netip.Addr
	Port   int
	// ModelCred and ControllerCred are the faces' Credential() values.
	ModelCred, ControllerCred string
	// Models maps a role (planner, computer_use, browser_use, terminal_use,
	// vision, or default) to a model the model face allows. Every role must be
	// covered, by its own entry or by default.
	Models           map[string]string
	MaxOutputTokens  int // 0 uses DefaultMaxOutputTokens
	MaxModelRequests int // 0 leaves the agent's own limit
}

type agentModel struct {
	Model           string `toml:"model"`
	BaseURL         string `toml:"base_url"`
	APIKey          string `toml:"api_key"`
	MaxOutputTokens int    `toml:"max_output_tokens"`
}

type agentConfig struct {
	Models   map[string]agentModel `toml:"models"`
	Services struct {
		ComputerURL string `toml:"computer_use_url"`
		BrowserURL  string `toml:"browser_url"`
		TerminalURL string `toml:"terminal_use_url"`
		AuthToken   string `toml:"auth_token"`
	} `toml:"services"`
	// Parser is explicit: the optional screenshot parser is off, never defaulted on.
	Parser struct {
		Enabled bool `toml:"enabled"`
	} `toml:"parser"`
	Limits *struct {
		MaxModelRequests int `toml:"max_model_requests"`
	} `toml:"limits,omitempty"`
}

// RenderAgentConfig returns the agent.toml bytes. Services use plain http (the
// agent's http_url accepts it) with the service as the path prefix the
// controller face routes on; model roles use the face's /v1 base, chat API.
// No [mcp], [transfer] or state_dir is written: MCP servers default to none, and
// the image sets NOCA_AGENT_STATE_DIR to the mounted volume.
func RenderAgentConfig(in RenderInput) ([]byte, error) {
	if !bridgeAddrOK(in.Bridge) || in.Port <= 0 || in.Port > 65535 ||
		!credRe.MatchString(in.ModelCred) || !credRe.MatchString(in.ControllerCred) ||
		in.MaxOutputTokens < 0 || in.MaxModelRequests < 0 {
		return nil, ErrRunSpec
	}
	valid := map[string]bool{"default": true}
	for _, r := range agentRoles {
		valid[r] = true
	}
	for role, m := range in.Models {
		if !valid[role] || !modelRe.MatchString(m) {
			return nil, ErrRunSpec
		}
	}
	if _, hasDefault := in.Models["default"]; !hasDefault {
		for _, r := range agentRoles {
			if _, ok := in.Models[r]; !ok {
				return nil, fmt.Errorf("%w: role %s has no model", ErrRunSpec, r)
			}
		}
	}
	base := "http://" + in.Bridge.String() + ":" + strconv.Itoa(in.Port)
	maxOut := in.MaxOutputTokens
	if maxOut == 0 {
		maxOut = DefaultMaxOutputTokens
	}
	var c agentConfig
	c.Models = map[string]agentModel{}
	for role, m := range in.Models {
		c.Models[role] = agentModel{Model: m, BaseURL: base + "/v1", APIKey: in.ModelCred, MaxOutputTokens: maxOut}
	}
	c.Services.ComputerURL = base + "/" + ServiceComputer
	c.Services.BrowserURL = base + "/" + ServiceBrowser
	c.Services.TerminalURL = base + "/" + ServiceTerminal
	c.Services.AuthToken = in.ControllerCred
	if in.MaxModelRequests > 0 {
		c.Limits = &struct {
			MaxModelRequests int `toml:"max_model_requests"`
		}{in.MaxModelRequests}
	}
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(c); err != nil {
		return nil, ErrRunSpec
	}
	return buf.Bytes(), nil
}
