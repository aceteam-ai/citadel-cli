package harnessregistry

import (
	"encoding/json"
	"strings"
	"testing"
)

const antigravityIdx = 5

func antigravityMap(t *testing.T, m map[string]any) map[string]any {
	t.Helper()
	return byID(t, m, "antigravity")
}

// parseErr marshals m and returns Parse's error (nil when it parses).
func parseErr(t *testing.T, m map[string]any) error {
	t.Helper()
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	_, err = Parse(data)
	return err
}

// mustRefuse asserts Parse refuses m with a message containing want and that
// the JSON schema refuses it too.
func mustRefuse(t *testing.T, m map[string]any, want string) {
	t.Helper()
	err := parseErr(t, m)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Parse err = %v, want it to contain %q", err, want)
	}
	data, _ := json.Marshal(m)
	var generic any
	_ = json.Unmarshal(data, &generic)
	if serr := compileSchema(t).Validate(generic); serr == nil {
		t.Fatalf("the schema accepted a document Parse refused (%v)", err)
	}
}

func TestRegistryAntigravityEntryIsSeatAuthenticatedWithACP(t *testing.T) {
	reg, err := Default()
	if err != nil {
		t.Fatal(err)
	}
	if reg.Harnesses[antigravityIdx].ID != "antigravity" {
		t.Fatalf("entry %d is %q", antigravityIdx, reg.Harnesses[antigravityIdx].ID)
	}
	e, ok := reg.Lookup("agy")
	if !ok || e.ID != "antigravity" {
		t.Fatalf("alias agy resolved to %v, %v", e, ok)
	}
	if e.Binary != "agy" || !e.HasTestedVersion("1.5.25") || e.Install.Method != InstallManual {
		t.Errorf("binary %q install %q tested %v", e.Binary, e.Install.Method, e.TestedVersions)
	}
	if e.AuthMode() != AuthSeat || e.Wire != WireNone || e.Gateway.Status != GatewayUnsupported {
		t.Errorf("auth %q wire %q gateway %q", e.AuthMode(), e.Wire, e.Gateway.Status)
	}
	g := e.Gateway
	if g.BaseURL.Kind != BindingNone || g.APIKey.Kind != BindingNone || g.TraceHeader.Kind != BindingNone || len(g.Models) != 0 {
		t.Errorf("a seat entry binds no gateway field: %+v", g)
	}
	if args, ok := TransportArgs(e.Headless); !ok || strings.Join(args, " ") != "--print" {
		t.Errorf("headless %q args %v", e.Headless, args)
	}
	args, ok := e.ACPLaunchArgs()
	if !ok || strings.Join(args, " ") != "acp" || e.SessionTransport != "acp" {
		t.Errorf("acp launch %v ok=%v transport %q", args, ok, e.SessionTransport)
	}
	// Anything not observed stays VERIFY rather than a guess.
	paths := strings.Join(e.VerifyPaths(), ",")
	for _, want := range []string{"config_isolation.config_dir.kind", "config_isolation.disable_autoupdate.kind",
		"instructions.disable.kind", "signals.auth.source", "signals.throttle.source", "usage_source", "mcp.config_shape"} {
		if !strings.Contains(paths, want) {
			t.Errorf("VerifyPaths lacks %q: %s", want, paths)
		}
	}
	if err := compileSchema(t).Validate(embeddedMap(t)); err != nil {
		t.Fatalf("schema: %v", err)
	}
}

// Every entry that predates auth and acp keeps its gateway behavior: no auth or
// acp key in the document, the gateway default, no ACP, a wire other than none.
func TestRegistryExistingEntriesKeepGatewayBehavior(t *testing.T) {
	reg, _ := Default()
	m := embeddedMap(t)
	for _, id := range []string{"opencode", "qwen", "pi", "claude", "codex"} {
		e, ok := reg.Lookup(id)
		if !ok {
			t.Fatalf("no %s", id)
		}
		raw := byID(t, m, id)
		if _, has := raw["auth"]; has {
			t.Errorf("%s gained an auth key", id)
		}
		if _, has := raw["acp"]; has {
			t.Errorf("%s gained an acp key", id)
		}
		if e.AuthMode() != AuthGateway || e.Wire == WireNone {
			t.Errorf("%s: auth %q wire %q", id, e.AuthMode(), e.Wire)
		}
		if args, ok := e.ACPLaunchArgs(); ok || args != nil {
			t.Errorf("%s declares ACP launch args %v", id, args)
		}
		if e.SessionTransport == "acp" {
			t.Errorf("%s names the acp transport without a declaration", id)
		}
	}
	// A supported gateway entry is unchanged: the fixture still parses with the
	// seat entry in the same document, and the supported rule still binds it.
	data, _ := json.Marshal(supportedMap(t))
	reg2, err := Parse(data)
	if err != nil {
		t.Fatalf("supported fixture with the seat entry: %v", err)
	}
	c, _ := reg2.Lookup("claude")
	if c.Gateway.Status != GatewaySupported || c.AuthMode() != AuthGateway {
		t.Errorf("claude = %s/%s", c.Gateway.Status, c.AuthMode())
	}
}

// The new entry parses next to a supported entry, and the stricter supported
// rule is not what admits it: a seat entry is never gateway supported, and
// forcing it to supported is refused by the seat rule.
func TestRegistrySeatEntryIsOutsideTheSupportedRule(t *testing.T) {
	m := supportedMap(t)
	if err := parseErr(t, m); err != nil {
		t.Fatalf("control: %v", err)
	}
	antigravityMap(t, m)["gateway"].(map[string]any)["status"] = "supported"
	mustRefuse(t, m, "a seat entry cannot have a gateway")
}

func TestRegistrySeatRuleRefusals(t *testing.T) {
	cases := []struct {
		name string
		edit func(a map[string]any)
		want string
	}{
		{"gateway unverified", func(a map[string]any) { a["gateway"].(map[string]any)["status"] = "unverified" }, "a seat entry cannot have a gateway"},
		{"base_url bound by template", func(a map[string]any) {
			a["gateway"].(map[string]any)["base_url"] = map[string]any{"kind": "template", "name": "pi_models_json", "slot": "baseUrl"}
		}, "binds no gateway"},
		{"base_url VERIFY", func(a map[string]any) { a["gateway"].(map[string]any)["base_url"] = map[string]any{"kind": "VERIFY"} }, "binds no gateway"},
		{"api_key env", func(a map[string]any) {
			a["gateway"].(map[string]any)["api_key"] = map[string]any{"kind": "env", "name": "OPENAI_API_KEY"}
		}, "binds no gateway"},
		{"trace header VERIFY", func(a map[string]any) {
			a["gateway"].(map[string]any)["trace_header"] = map[string]any{"kind": "VERIFY"}
		}, "binds no gateway"},
		{"model binding", func(a map[string]any) {
			a["gateway"].(map[string]any)["models"] = []any{map[string]any{"role": "primary", "binding": map[string]any{"kind": "none"}}}
		}, "binds no gateway"},
		{"wire kept openai_chat", func(a map[string]any) { a["wire"] = "openai_chat" }, "wire none is for"},
		{"unknown auth mode", func(a map[string]any) { a["auth"] = "oauth" }, "unknown auth"},
		{"empty auth", func(a map[string]any) { a["auth"] = "" }, "unknown auth"},
		{"null auth", func(a map[string]any) { a["auth"] = nil }, "null is not allowed"},
		{"auth with other case", func(a map[string]any) { delete(a, "auth"); a["Auth"] = "seat" }, "not an exact field name"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := embeddedMap(t)
			c.edit(antigravityMap(t, m))
			mustRefuse(t, m, c.want)
		})
	}
}

// wire none is the "no gateway wire" value and belongs to seat entries only.
func TestRegistryWireNoneOnlyWithSeatAuth(t *testing.T) {
	m := embeddedMap(t)
	byID(t, m, "claude")["wire"] = "none"
	mustRefuse(t, m, "wire none is for")

	m = embeddedMap(t)
	delete(antigravityMap(t, m), "auth") // wire none with the gateway default
	mustRefuse(t, m, "wire none is for")

	m = embeddedMap(t)
	antigravityMap(t, m)["auth"] = "gateway"
	mustRefuse(t, m, "wire none is for")

	// Control: spelling the default out on an ordinary entry is accepted.
	m = embeddedMap(t)
	byID(t, m, "claude")["auth"] = "gateway"
	if err := parseErr(t, m); err != nil {
		t.Fatalf("explicit auth gateway: %v", err)
	}
}

// A seat lives in the harness's own config directory, so a seat entry cannot
// name an environment variable that relocates it.
func TestRegistrySeatEntryCannotRelocateConfigDir(t *testing.T) {
	old := allowedEnv["antigravity"]
	allowedEnv["antigravity"] = map[envClass][]string{classConfigDir: {"CODEX_HOME"}}
	t.Cleanup(func() { allowedEnv["antigravity"] = old })

	m := embeddedMap(t)
	antigravityMap(t, m)["config_isolation"].(map[string]any)["config_dir"] = map[string]any{"kind": "env", "name": "CODEX_HOME"}
	mustRefuse(t, m, "cannot relocate its config dir")

	// Control: the same binding on a gateway-style entry parses, so the seat
	// rule is what refused it.
	m = embeddedMap(t)
	ag := antigravityMap(t, m)
	delete(ag, "auth")
	delete(ag, "acp")
	ag["wire"] = "openai_chat"
	ag["session_transport"] = "VERIFY"
	ag["config_isolation"].(map[string]any)["config_dir"] = map[string]any{"kind": "env", "name": "CODEX_HOME"}
	if err := parseErr(t, m); err != nil {
		t.Fatalf("control: %v", err)
	}
}

func TestRegistryACPDeclarationRefusals(t *testing.T) {
	cases := []struct {
		name string
		edit func(a map[string]any)
		want string
	}{
		{"unknown support", func(a map[string]any) { a["acp"].(map[string]any)["support"] = "maybe" }, "unknown acp support"},
		{"unknown launch id", func(a map[string]any) { a["acp"].(map[string]any)["launch"] = "bash_c" }, "not in the launch table"},
		{"launch carrying argv", func(a map[string]any) {
			a["acp"].(map[string]any)["launch"] = "acp --dangerously-skip-permissions"
		}, "not in the launch table"},
		{"argv field", func(a map[string]any) { a["acp"].(map[string]any)["args"] = []any{"--dangerously-skip-permissions"} }, "unknown field"},
		{"support yes without launch", func(a map[string]any) { delete(a["acp"].(map[string]any), "launch") }, "not in the launch table"},
		{"support no with launch", func(a map[string]any) { a["acp"].(map[string]any)["support"] = "no" }, "acp launch is only for support yes"},
		// Only the schema's else-branch (a launch id without support yes) refuses
		// this one: the transport is not acp, so no transport rule applies.
		{"support no with launch on another transport", func(a map[string]any) {
			a["acp"].(map[string]any)["support"] = "no"
			a["session_transport"] = "VERIFY"
		}, "acp launch is only for support yes"},
		{"VERIFY support with launch", func(a map[string]any) { a["acp"].(map[string]any)["support"] = "VERIFY" }, "acp launch is only for support yes"},
		{"support yes on another transport", func(a map[string]any) { a["session_transport"] = "VERIFY" }, "needs session_transport acp"},
		{"acp transport without a declaration", func(a map[string]any) { delete(a, "acp") }, "needs an acp declaration"},
		{"acp transport with support no", func(a map[string]any) { a["acp"] = map[string]any{"support": "no"} }, "needs acp support yes"},
		{"null acp", func(a map[string]any) { a["acp"] = nil }, "null is not allowed"},
		{"acp is not an object", func(a map[string]any) { a["acp"] = "yes" }, "decode registry"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := embeddedMap(t)
			c.edit(antigravityMap(t, m))
			mustRefuse(t, m, c.want)
		})
	}

	// Control: an entry that says support no on another transport parses.
	m := embeddedMap(t)
	a := antigravityMap(t, m)
	a["acp"] = map[string]any{"support": "no"}
	a["session_transport"] = "VERIFY"
	if err := parseErr(t, m); err != nil {
		t.Fatalf("acp support no: %v", err)
	}
}

// No word of an ACP launch comes from data: the registry carries only a closed
// id, and the argv is the code table's, returned as a copy. No environment
// variable or flag outside the closed tables can be named for the seat entry.
func TestRegistryNoDataSourcedArgvOrEnvForSeatAndACP(t *testing.T) {
	reg, _ := Default()
	e, _ := reg.Lookup("antigravity")
	a, _ := e.ACPLaunchArgs()
	a[0] = "mutated"
	if b, _ := e.ACPLaunchArgs(); b[0] != "acp" {
		t.Error("ACPLaunchArgs exposes the code table")
	}
	// A hand-built entry with an unknown launch id has no argv, and Validate
	// refuses it.
	forged := *e
	forged.ACP = &ACP{Support: "yes", Launch: "acp --anything"}
	if args, ok := forged.ACPLaunchArgs(); ok || args != nil {
		t.Errorf("forged launch id produced argv %v", args)
	}
	if err := forged.Validate(); err == nil {
		t.Error("Validate accepted a forged launch id")
	}
	// Every launch row is fixed words only.
	for _, id := range ACPLaunchIDs() {
		for _, w := range acpLaunchArgs[id] {
			if w == "" || strings.ContainsAny(w, " =$`;\"'\n") {
				t.Errorf("launch row %s has the word %q", id, w)
			}
		}
	}
	// The seat entry has no allowed environment name in any class.
	for _, class := range []envClass{classBaseURL, classAPIKey, classModel, classTrace, classConfigDir,
		classAutoupdate, classProjectConfig, classInstructions} {
		if n := allowedEnv["antigravity"][class]; len(n) != 0 {
			t.Errorf("antigravity may bind %v as %s", n, class)
		}
	}
	// A variable another harness may bind is refused for this one by the
	// allowlist, and a flag outside the closed table cannot be named.
	m := embeddedMap(t)
	antigravityMap(t, m)["config_isolation"].(map[string]any)["disable_autoupdate"] = map[string]any{"kind": "env", "name": "DISABLE_AUTOUPDATER", "value": "1"}
	// (the schema enumerates names across harnesses, so only Parse can refuse it)
	if err := parseErr(t, m); err == nil || !strings.Contains(err.Error(), "not an allowed") {
		t.Fatalf("another harness's variable: err = %v", err)
	}
	m = embeddedMap(t)
	antigravityMap(t, m)["instructions"].(map[string]any)["disable"] = map[string]any{"kind": "flag", "name": "--dangerously-skip-permissions"}
	mustRefuse(t, m, "not in the allowed flag table")
}

// The schema carries the same closed enums as the Go tables.
func TestRegistrySchemaEnumsMatchTables(t *testing.T) {
	var s struct {
		Defs struct {
			Entry struct {
				Properties map[string]struct {
					Enum       []string `json:"enum"`
					Properties map[string]struct {
						Enum []string `json:"enum"`
					} `json:"properties"`
				} `json:"properties"`
			} `json:"entry"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(SchemaJSON(), &s); err != nil {
		t.Fatal(err)
	}
	p := s.Defs.Entry.Properties
	if got, want := strings.Join(p["auth"].Enum, ","), "gateway,seat"; got != want {
		t.Errorf("schema auth enum %s, want %s", got, want)
	}
	if got, want := strings.Join(p["acp"].Properties["launch"].Enum, ","), strings.Join(ACPLaunchIDs(), ","); got != want {
		t.Errorf("schema acp launch enum %s, want %s", got, want)
	}
	if len(p["headless"].Enum) != len(TransportIDs()) {
		t.Errorf("schema headless enum %v, want the transport table %v", p["headless"].Enum, TransportIDs())
	}
	for _, id := range TransportIDs() {
		found := false
		for _, v := range p["headless"].Enum {
			found = found || v == id
		}
		if !found {
			t.Errorf("schema headless enum lacks %s", id)
		}
	}
}

// ACPLaunchArgs answers only for support yes: a hand-built entry that carries a
// valid launch id with any other support, or no declaration at all, gets no argv.
func TestACPLaunchArgsRequiresSupportYes(t *testing.T) {
	reg, _ := Default()
	base, _ := reg.Lookup("antigravity")
	if args, ok := base.ACPLaunchArgs(); !ok || len(args) != 1 {
		t.Fatalf("control: %v %v", args, ok)
	}
	for _, support := range []string{"no", Verify, "", "YES", "yes "} {
		e := *base
		e.ACP = &ACP{Support: support, Launch: "antigravity_acp"}
		if args, ok := e.ACPLaunchArgs(); ok || args != nil {
			t.Errorf("support %q with a valid launch id returned %v", support, args)
		}
	}
	e := *base
	e.ACP = nil
	if args, ok := e.ACPLaunchArgs(); ok || args != nil {
		t.Errorf("no declaration returned %v", args)
	}
}

// A transport that needs its prompt directly after the prefix says so in the
// code table, and no other transport claims it.
func TestPromptAdjacencyIsDeclaredForTheAntigravityPrintTransport(t *testing.T) {
	if !PromptMustFollowPrefix("antigravity_print") {
		t.Error("antigravity_print must keep the prompt directly after --print")
	}
	for _, id := range TransportIDs() {
		if id != "antigravity_print" && PromptMustFollowPrefix(id) {
			t.Errorf("%s unexpectedly claims prompt adjacency", id)
		}
	}
	if PromptMustFollowPrefix("no_such_transport") {
		t.Error("an unknown transport claims adjacency")
	}
}

// A hand-built entry that names a real launch id without support yes (or with no
// declaration at all) has no ACP argv: the code table is only reached through a
// declared "yes".
func TestACPLaunchArgsRequiresSupportYesEvenWhenHandBuilt(t *testing.T) {
	reg, _ := Default()
	e, _ := reg.Lookup("antigravity")
	if _, ok := e.ACPLaunchArgs(); !ok {
		t.Fatal("control: the shipped entry has no ACP argv")
	}
	for _, support := range []string{"no", "VERIFY", "", "Yes"} {
		forged := *e
		forged.ACP = &ACP{Support: support, Launch: e.ACP.Launch}
		if args, ok := forged.ACPLaunchArgs(); ok || args != nil {
			t.Errorf("support %q produced argv %v", support, args)
		}
	}
	forged := *e
	forged.ACP = nil
	if args, ok := forged.ACPLaunchArgs(); ok || args != nil {
		t.Errorf("an entry without a declaration produced argv %v", args)
	}
}
