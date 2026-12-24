package harnessregistry

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

func embeddedMap(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(EmbeddedJSON(), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func harnessAt(m map[string]any, i int) map[string]any {
	return m["harnesses"].([]any)[i].(map[string]any)
}

func byID(t *testing.T, m map[string]any, id string) map[string]any {
	t.Helper()
	for _, h := range m["harnesses"].([]any) {
		if hm := h.(map[string]any); hm["id"] == id {
			return hm
		}
	}
	t.Fatalf("no harness %q", id)
	return nil
}

// supportedMap returns the embedded document with claude (which binds every
// variable, the config dir and the autoupdate switch) marked supported. The
// shipped registry has no supported entry yet and claude's project-config switch
// is still VERIFY, so the fixture marks that one not_applicable to satisfy the
// supported rule; rules about supported entries run on this.
func supportedMap(t *testing.T) map[string]any {
	t.Helper()
	m := embeddedMap(t)
	e := byID(t, m, "claude")
	e["gateway"].(map[string]any)["status"] = "supported"
	e["config_isolation"].(map[string]any)["disable_project_config"] = map[string]any{"kind": "not_applicable"}
	return m
}

// supportedMapInto applies the supported-fixture edits to m and returns it.
func supportedMapInto(t *testing.T, m map[string]any) map[string]any {
	t.Helper()
	e := byID(t, m, "claude")
	e["gateway"].(map[string]any)["status"] = "supported"
	e["config_isolation"].(map[string]any)["disable_project_config"] = map[string]any{"kind": "not_applicable"}
	return m
}

func compileSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	c := jsonschema.NewCompiler()
	c.Draft = jsonschema.Draft2020
	// Draft 2020 treats format as an annotation by default; assert it so the
	// stderr pattern "regex" format is checked like Parse checks it.
	c.AssertFormat = true
	if err := c.AddResource("registry.schema.json", bytes.NewReader(SchemaJSON())); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile("registry.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestEmbeddedRegistryParsesAndMatchesSchema(t *testing.T) {
	reg, err := Default()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range reg.Harnesses {
		ids = append(ids, e.ID)
	}
	if got, want := strings.Join(ids, ","), "opencode,qwen,pi,claude,codex,antigravity"; got != want {
		t.Fatalf("ids = %s, want %s", got, want)
	}
	if err := compileSchema(t).Validate(embeddedMap(t)); err != nil {
		t.Fatalf("embedded registry violates its schema: %v", err)
	}
}

type mutation struct {
	name string
	edit func(m map[string]any)
	// parseOnly marks rules the JSON Schema cannot express (cross-entry or
	// cross-field), so only Parse is expected to refuse them.
	parseOnly bool
}

func TestParseAndSchemaRefuseBadDocuments(t *testing.T) {
	cases := []mutation{
		{name: "unknown top-level field", edit: func(m map[string]any) { m["extra"] = 1 }},
		{name: "unknown entry field", edit: func(m map[string]any) { harnessAt(m, 0)["argv"] = []any{"rm"} }},
		{name: "unknown nested field", edit: func(m map[string]any) {
			harnessAt(m, 0)["gateway"].(map[string]any)["command"] = "x"
		}},
		{name: "bad schema version", edit: func(m map[string]any) { m["schema_version"] = 2 }},
		{name: "unknown wire", edit: func(m map[string]any) { harnessAt(m, 0)["wire"] = "grpc" }},
		{name: "unknown gateway status", edit: func(m map[string]any) {
			harnessAt(m, 0)["gateway"].(map[string]any)["status"] = "maybe"
		}},
		{name: "unknown transport id", edit: func(m map[string]any) { harnessAt(m, 0)["headless"] = "bash_c" }},
		{name: "curl install method", edit: func(m map[string]any) {
			harnessAt(m, 0)["install"] = map[string]any{"method": "curl_bash"}
		}},
		{name: "npm without pinned version", edit: func(m map[string]any) {
			delete(harnessAt(m, 0)["install"].(map[string]any), "version")
		}},
		{name: "manual install with package", edit: func(m map[string]any) {
			harnessAt(m, 2)["install"] = map[string]any{"method": "manual", "package": "pi"}
		}},
		{name: "binary with a path", edit: func(m map[string]any) { harnessAt(m, 0)["binary"] = "/usr/bin/opencode" }},
		{name: "bad tested date", edit: func(m map[string]any) {
			harnessAt(m, 0)["tested_versions"] = []any{map[string]any{"version": "1.0.0", "date": "2026-13-45"}}
		}},
		{name: "bad tested version", edit: func(m map[string]any) {
			harnessAt(m, 0)["tested_versions"] = []any{map[string]any{"version": "latest", "date": "2026-12-02"}}
		}},
		{name: "exit code out of range", edit: func(m map[string]any) {
			harnessAt(m, 0)["signals"].(map[string]any)["crash"] = map[string]any{"source": "observed", "exit_codes": []any{256}}
		}},
		{name: "VERIFY signal with patterns", edit: func(m map[string]any) {
			harnessAt(m, 0)["signals"].(map[string]any)["crash"] = map[string]any{"source": "VERIFY", "stderr_patterns": []any{"x"}}
		}},
		// citadel-cli#2228: Parse and the schema agree on lists and signals.
		{name: "VERIFY signal with empty lists", edit: func(m map[string]any) {
			harnessAt(m, 0)["signals"].(map[string]any)["crash"] = map[string]any{"source": "VERIFY", "exit_codes": []any{}, "stderr_patterns": []any{}}
		}},
		{name: "observed signal with no codes", edit: func(m map[string]any) {
			harnessAt(m, 0)["signals"].(map[string]any)["crash"] = map[string]any{"source": "observed"}
		}},
		{name: "observed signal with empty lists", edit: func(m map[string]any) {
			harnessAt(m, 0)["signals"].(map[string]any)["crash"] = map[string]any{"source": "observed", "exit_codes": []any{}, "stderr_patterns": []any{}}
		}},
		{name: "observed signal with null codes", edit: func(m map[string]any) {
			harnessAt(m, 0)["signals"].(map[string]any)["crash"] = map[string]any{"source": "observed", "exit_codes": nil, "stderr_patterns": []any{"x"}}
		}},
		{name: "stderr pattern that does not compile", edit: func(m map[string]any) {
			harnessAt(m, 0)["signals"].(map[string]any)["crash"] = map[string]any{"source": "observed", "stderr_patterns": []any{"("}}
		}},
		{name: "absent aliases", edit: func(m map[string]any) { delete(harnessAt(m, 0), "aliases") }},
		{name: "null aliases", edit: func(m map[string]any) { harnessAt(m, 0)["aliases"] = nil }},
		{name: "absent tested_versions", edit: func(m map[string]any) { delete(harnessAt(m, 0), "tested_versions") }},
		{name: "null tested_versions", edit: func(m map[string]any) { harnessAt(m, 0)["tested_versions"] = nil }},
		{name: "absent models", edit: func(m map[string]any) { delete(harnessAt(m, 0)["gateway"].(map[string]any), "models") }},
		{name: "null models", edit: func(m map[string]any) { harnessAt(m, 0)["gateway"].(map[string]any)["models"] = nil }},
		{name: "absent instruction reads", edit: func(m map[string]any) {
			delete(harnessAt(m, 0)["instructions"].(map[string]any), "reads")
		}},
		{name: "null instruction reads", edit: func(m map[string]any) {
			harnessAt(m, 0)["instructions"].(map[string]any)["reads"] = nil
		}},
		{name: "null harnesses", edit: func(m map[string]any) { m["harnesses"] = nil }},
		{name: "unknown template id", edit: func(m map[string]any) {
			harnessAt(m, 0)["gateway"].(map[string]any)["base_url"] = map[string]any{"kind": "template", "name": "evil", "slot": "baseURL"}
		}},
		{name: "env binding with lowercase name", edit: func(m map[string]any) {
			harnessAt(m, 1)["gateway"].(map[string]any)["base_url"] = map[string]any{"kind": "env", "name": "base url"}
		}},
		{name: "flag with whitespace", edit: func(m map[string]any) {
			harnessAt(m, 2)["instructions"].(map[string]any)["disable"] = map[string]any{"kind": "flag", "name": "--a --b"}
		}},
		{name: "supported with VERIFY base url", edit: func(m map[string]any) {
			e := byID(t, supportedMapInto(t, m), "claude")
			e["gateway"].(map[string]any)["base_url"] = map[string]any{"kind": "VERIFY"}
		}},
		{name: "supported without primary model", edit: func(m map[string]any) {
			e := byID(t, supportedMapInto(t, m), "claude")
			e["gateway"].(map[string]any)["models"] = []any{}
		}},
		{name: "supported with VERIFY config_dir", edit: func(m map[string]any) {
			e := byID(t, supportedMapInto(t, m), "claude")
			e["config_isolation"].(map[string]any)["config_dir"] = map[string]any{"kind": "VERIFY"}
		}},
		{name: "supported with VERIFY disable_autoupdate", edit: func(m map[string]any) {
			e := byID(t, supportedMapInto(t, m), "claude")
			e["config_isolation"].(map[string]any)["disable_autoupdate"] = map[string]any{"kind": "VERIFY"}
		}},
		{name: "supported with none disable_autoupdate", edit: func(m map[string]any) {
			e := byID(t, supportedMapInto(t, m), "claude")
			e["config_isolation"].(map[string]any)["disable_autoupdate"] = map[string]any{"kind": "none"}
		}},
		{name: "not_applicable base_url", edit: func(m map[string]any) {
			byID(t, m, "claude")["gateway"].(map[string]any)["base_url"] = map[string]any{"kind": "not_applicable"}
		}},
		{name: "not_applicable api_key", edit: func(m map[string]any) {
			byID(t, m, "claude")["gateway"].(map[string]any)["api_key"] = map[string]any{"kind": "not_applicable"}
		}},
		{name: "not_applicable model binding", edit: func(m map[string]any) {
			byID(t, m, "claude")["gateway"].(map[string]any)["models"] = []any{
				map[string]any{"role": "primary", "binding": map[string]any{"kind": "not_applicable"}}}
		}},
		{name: "not_applicable config_dir on an unverified entry", edit: func(m map[string]any) {
			byID(t, m, "claude")["config_isolation"].(map[string]any)["config_dir"] = map[string]any{"kind": "not_applicable"}
		}},
		{name: "not_applicable disable_autoupdate on an unverified entry", edit: func(m map[string]any) {
			byID(t, m, "claude")["config_isolation"].(map[string]any)["disable_autoupdate"] = map[string]any{"kind": "not_applicable"}
		}},
		{name: "config_dir value dot", edit: func(m map[string]any) {
			byID(t, m, "claude")["config_isolation"].(map[string]any)["config_dir"] = map[string]any{"kind": "env", "name": "CLAUDE_CONFIG_DIR", "value": "."}
		}},
		{name: "config_dir value dotdot", edit: func(m map[string]any) {
			byID(t, m, "claude")["config_isolation"].(map[string]any)["config_dir"] = map[string]any{"kind": "env", "name": "CLAUDE_CONFIG_DIR", "value": ".."}
		}},
		{name: "config_dir relative value", edit: func(m map[string]any) {
			byID(t, m, "claude")["config_isolation"].(map[string]any)["config_dir"] = map[string]any{"kind": "env", "name": "CLAUDE_CONFIG_DIR", "value": "repo"}
		}},
		{name: "config_dir value with a separator", edit: func(m map[string]any) {
			byID(t, m, "claude")["config_isolation"].(map[string]any)["config_dir"] = map[string]any{"kind": "env", "name": "CLAUDE_CONFIG_DIR", "value": "a/b"}
		}},
		{name: "supported with VERIFY disable_project_config", edit: func(m map[string]any) {
			e := byID(t, supportedMapInto(t, m), "claude")
			e["config_isolation"].(map[string]any)["disable_project_config"] = map[string]any{"kind": "VERIFY"}
		}},
		{name: "supported with none disable_project_config", edit: func(m map[string]any) {
			e := byID(t, supportedMapInto(t, m), "claude")
			e["config_isolation"].(map[string]any)["disable_project_config"] = map[string]any{"kind": "none"}
		}},
		{name: "supported with VERIFY instructions.disable", edit: func(m map[string]any) {
			e := byID(t, supportedMapInto(t, m), "claude")
			e["instructions"].(map[string]any)["disable"] = map[string]any{"kind": "VERIFY"}
		}},
		{name: "supported with none instructions.disable", edit: func(m map[string]any) {
			e := byID(t, supportedMapInto(t, m), "claude")
			e["instructions"].(map[string]any)["disable"] = map[string]any{"kind": "none"}
		}},
		{name: "supported with VERIFY trace_header", edit: func(m map[string]any) {
			e := byID(t, supportedMapInto(t, m), "claude")
			e["gateway"].(map[string]any)["trace_header"] = map[string]any{"kind": "VERIFY"}
		}},
		{name: "supported with none trace_header", edit: func(m map[string]any) {
			e := byID(t, supportedMapInto(t, m), "claude")
			e["gateway"].(map[string]any)["trace_header"] = map[string]any{"kind": "none"}
		}},
		{name: "not_applicable config_dir on a supported entry", edit: func(m map[string]any) {
			e := byID(t, supportedMapInto(t, m), "claude")
			e["config_isolation"].(map[string]any)["config_dir"] = map[string]any{"kind": "not_applicable"}
		}},
		{name: "not_applicable disable_autoupdate on a supported entry", edit: func(m map[string]any) {
			e := byID(t, supportedMapInto(t, m), "claude")
			e["config_isolation"].(map[string]any)["disable_autoupdate"] = map[string]any{"kind": "not_applicable"}
		}},
		{name: "not_applicable with a name", edit: func(m map[string]any) {
			harnessAt(m, 0)["gateway"].(map[string]any)["trace_header"] = map[string]any{"kind": "not_applicable", "name": "X"}
		}},
		{name: "flag switch with a value", edit: func(m map[string]any) {
			harnessAt(m, 3)["instructions"].(map[string]any)["disable"] = map[string]any{"kind": "flag", "name": "--bare", "value": "x"}
		}},
		{name: "flag switch with a value on another entry", edit: func(m map[string]any) {
			harnessAt(m, 2)["instructions"].(map[string]any)["disable"] = map[string]any{"kind": "flag", "name": "--no-context-files", "value": "1"}
		}},
		{name: "allowed env name in the wrong class", edit: func(m map[string]any) {
			harnessAt(m, 3)["gateway"].(map[string]any)["base_url"] = map[string]any{"kind": "env", "name": "ANTHROPIC_API_KEY"}
		}},
		{name: "env name of another harness", parseOnly: true, edit: func(m map[string]any) {
			harnessAt(m, 3)["gateway"].(map[string]any)["api_key"] = map[string]any{"kind": "env", "name": "OPENAI_API_KEY"}
		}},
		{name: "env binding on a harness with no env names", parseOnly: true, edit: func(m map[string]any) {
			harnessAt(m, 2)["gateway"].(map[string]any)["api_key"] = map[string]any{"kind": "env", "name": "OPENAI_API_KEY"}
		}},
		{name: "loader env as a binding", edit: func(m map[string]any) {
			harnessAt(m, 1)["gateway"].(map[string]any)["base_url"] = map[string]any{"kind": "env", "name": "NODE_OPTIONS"}
		}},
		{name: "loader env as a switch", edit: func(m map[string]any) {
			harnessAt(m, 0)["config_isolation"].(map[string]any)["disable_autoupdate"] = map[string]any{"kind": "env", "name": "LD_PRELOAD", "value": "1"}
		}},
		{name: "dyld env as a switch", edit: func(m map[string]any) {
			harnessAt(m, 0)["config_isolation"].(map[string]any)["disable_autoupdate"] = map[string]any{"kind": "env", "name": "DYLD_INSERT_LIBRARIES"}
		}},
		{name: "PATH as a switch", edit: func(m map[string]any) {
			harnessAt(m, 0)["config_isolation"].(map[string]any)["disable_autoupdate"] = map[string]any{"kind": "env", "name": "PATH", "value": "x"}
		}},
		{name: "flag outside the allowed table", edit: func(m map[string]any) {
			harnessAt(m, 2)["instructions"].(map[string]any)["disable"] = map[string]any{"kind": "flag", "name": "--dangerously-skip-permissions"}
		}},
		{name: "switch value starting with a dash", edit: func(m map[string]any) {
			harnessAt(m, 0)["config_isolation"].(map[string]any)["disable_autoupdate"] = map[string]any{"kind": "env", "name": "OPENCODE_DISABLE_AUTOUPDATE", "value": "--inspect"}
		}},
		{name: "repeated tested version", parseOnly: true, edit: func(m map[string]any) {
			tv := map[string]any{"version": "1.0.0", "date": "2026-12-02"}
			harnessAt(m, 0)["tested_versions"] = []any{tv, tv}
		}},
		{name: "too many entries", edit: func(m map[string]any) {
			hs := m["harnesses"].([]any)
			for i := 0; i < MaxEntries; i++ {
				c := map[string]any{}
				b, _ := json.Marshal(hs[0])
				_ = json.Unmarshal(b, &c)
				c["id"] = fmt.Sprintf("h%d", i)
				c["aliases"] = []any{}
				hs = append(hs, c)
			}
			m["harnesses"] = hs
		}},
		{name: "duplicate id", parseOnly: true, edit: func(m map[string]any) { harnessAt(m, 1)["id"] = "opencode" }},
		{name: "alias collides with id", parseOnly: true, edit: func(m map[string]any) { harnessAt(m, 1)["aliases"] = []any{"pi"} }},
		{name: "alias collides with alias", parseOnly: true, edit: func(m map[string]any) {
			harnessAt(m, 1)["aliases"] = []any{"same"}
			harnessAt(m, 3)["aliases"] = []any{"same"}
		}},
		{name: "responses wire marked supported", parseOnly: true, edit: func(m map[string]any) {
			e := byID(t, supportedMapInto(t, m), "claude")
			e["wire"] = "openai_responses"
		}},
	}
	schema := compileSchema(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := embeddedMap(t)
			tc.edit(m)
			data, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Parse(data); err == nil {
				t.Fatal("Parse accepted a bad document")
			}
			if !tc.parseOnly {
				var generic any
				_ = json.Unmarshal(data, &generic)
				if err := schema.Validate(generic); err == nil {
					t.Fatal("schema accepted a bad document")
				}
			}
		})
	}
}

// refusedEnvNames are variables that change what runs or where traffic goes. No
// binding or switch of any class may name one.
var refusedEnvNames = []string{
	"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "SOCKS_PROXY",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE",
	"GIT_SSH_COMMAND", "GIT_ASKPASS", "GIT_CONFIG_COUNT", "GIT_CONFIG_GLOBAL", "GIT_EXEC_PATH", "GIT_PAGER",
	"EDITOR", "VISUAL", "PAGER", "BROWSER",
	"PROMPT_COMMAND", "PS1", "PS4", "BASH_ENV", "ENV", "ZDOTDIR", "SHELL", "IFS",
	"ELECTRON_RUN_AS_NODE", "ELECTRON_ENABLE_LOGGING", "NODE_OPTIONS", "NODE_PATH",
	"COMSPEC", "PATHEXT", "SYSTEMROOT", "WINDIR", "USERPROFILE", "TEMP", "TMP", "APPDATA",
	"LD_PRELOAD", "LD_LIBRARY_PATH", "DYLD_INSERT_LIBRARIES", "PATH", "HOME", "XDG_CONFIG_HOME",
	"JAVA_TOOL_OPTIONS", "PYTHONPATH", "BUN_INSTALL", "NPM_CONFIG_PREFIX", "CLAUDE_CODE_SHELL_PREFIX",
}

// Each refused name is refused at every binding and switch position, by Parse
// and by the schema.
func TestEnvNameAllowlistRefusesEveryDangerousClass(t *testing.T) {
	positions := map[string]func(m map[string]any, name string){
		"base_url": func(m map[string]any, n string) {
			byID(t, m, "claude")["gateway"].(map[string]any)["base_url"] = map[string]any{"kind": "env", "name": n}
		},
		"api_key": func(m map[string]any, n string) {
			byID(t, m, "claude")["gateway"].(map[string]any)["api_key"] = map[string]any{"kind": "env", "name": n}
		},
		"trace_header": func(m map[string]any, n string) {
			byID(t, m, "claude")["gateway"].(map[string]any)["trace_header"] = map[string]any{"kind": "env", "name": n}
		},
		"model": func(m map[string]any, n string) {
			byID(t, m, "claude")["gateway"].(map[string]any)["models"] = []any{
				map[string]any{"role": "primary", "binding": map[string]any{"kind": "env", "name": n}}}
		},
		"config_dir": func(m map[string]any, n string) {
			byID(t, m, "claude")["config_isolation"].(map[string]any)["config_dir"] = map[string]any{"kind": "env", "name": n}
		},
		"disable_autoupdate": func(m map[string]any, n string) {
			byID(t, m, "claude")["config_isolation"].(map[string]any)["disable_autoupdate"] = map[string]any{"kind": "env", "name": n, "value": "1"}
		},
		"disable_project_config": func(m map[string]any, n string) {
			byID(t, m, "opencode")["config_isolation"].(map[string]any)["disable_project_config"] = map[string]any{"kind": "env", "name": n, "value": "1"}
		},
		"instructions.disable": func(m map[string]any, n string) {
			byID(t, m, "opencode")["instructions"].(map[string]any)["disable"] = map[string]any{"kind": "env", "name": n, "value": "1"}
		},
	}
	schema := compileSchema(t)
	for pos, set := range positions {
		for _, name := range refusedEnvNames {
			m := embeddedMap(t)
			set(m, name)
			data, _ := json.Marshal(m)
			if _, err := Parse(data); err == nil {
				t.Errorf("%s: Parse accepted env name %s", pos, name)
			}
			var generic any
			_ = json.Unmarshal(data, &generic)
			if schema.Validate(generic) == nil {
				t.Errorf("%s: schema accepted env name %s", pos, name)
			}
		}
	}
}

// Every name the Go table allows parses where it belongs, and the schema's
// per-class enums list exactly the table's names.
func TestEnvAllowlistMatchesSchemaEnums(t *testing.T) {
	var doc struct {
		Defs map[string]struct {
			Enum []string `json:"enum"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(SchemaJSON(), &doc); err != nil {
		t.Fatal(err)
	}
	for _, class := range []envClass{classBaseURL, classAPIKey, classModel, classTrace, classConfigDir,
		classAutoupdate, classProjectConfig, classInstructions} {
		got := append([]string(nil), doc.Defs["envName_"+string(class)].Enum...)
		want := envNamesForClass(class)
		sort.Strings(got)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s: schema enum %v, table %v", class, got, want)
		}
	}
}

// not_applicable is a fact only for the project-config switch, the instruction
// switch and the trace header, on any entry.
func TestNotApplicableAcceptedOnlyAtItsThreePositions(t *testing.T) {
	m := embeddedMap(t)
	e := byID(t, m, "pi")
	e["gateway"].(map[string]any)["trace_header"] = map[string]any{"kind": "not_applicable"}
	e["config_isolation"].(map[string]any)["disable_project_config"] = map[string]any{"kind": "not_applicable"}
	e["instructions"].(map[string]any)["disable"] = map[string]any{"kind": "not_applicable"}
	data, _ := json.Marshal(m)
	if _, err := Parse(data); err != nil {
		t.Fatalf("not_applicable at its three positions: %v", err)
	}
	var generic any
	_ = json.Unmarshal(data, &generic)
	if err := compileSchema(t).Validate(generic); err != nil {
		t.Fatalf("schema refuses not_applicable at its three positions: %v", err)
	}
}

// The wire rule alone refuses this fixture: a fully bound, otherwise supported
// entry on the responses wire.
func TestResponsesWireCannotBeSupported(t *testing.T) {
	m := supportedMapInto(t, embeddedMap(t))
	data, _ := json.Marshal(m)
	if _, err := Parse(data); err != nil {
		t.Fatalf("control fixture must parse: %v", err)
	}
	byID(t, m, "claude")["wire"] = "openai_responses"
	data, _ = json.Marshal(m)
	_, err := Parse(data)
	if err == nil || !strings.Contains(err.Error(), "openai_responses wire") {
		t.Fatalf("err = %v, want the responses wire refusal", err)
	}
}

func TestParseRefusesAlternateCaseAndDuplicateKeys(t *testing.T) {
	good := string(EmbeddedJSON())
	for name, doc := range map[string]string{
		"alternate case": strings.Replace(good, `"display_name"`, `"Display_Name"`, 1),
		"duplicate key":  strings.Replace(good, `"schema_version": 1,`, `"schema_version": 1, "schema_version": 1,`, 1),
		"nested upper":   strings.Replace(good, `"method": "npm"`, `"METHOD": "npm"`, 1),
	} {
		if doc == good {
			t.Fatalf("%s: fixture edit did not apply", name)
		}
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := Parse([]byte(good)); err != nil {
		t.Fatal(err)
	}
}

func TestParseRefusesOversizedAndTrailingData(t *testing.T) {
	big := append(EmbeddedJSON(), bytes.Repeat([]byte(" "), MaxBytes)...)
	if _, err := Parse(big); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("oversized file: err = %v", err)
	}
	if _, err := Parse(append(EmbeddedJSON(), []byte(`{"schema_version":1}`)...)); err == nil {
		t.Fatal("trailing document accepted")
	}
	if _, err := Parse([]byte(`not json`)); err == nil {
		t.Fatal("garbage accepted")
	}
}

func TestSupportedGatewayEntriesNameEveryVariable(t *testing.T) {
	data, _ := json.Marshal(supportedMap(t))
	reg, err := Parse(data)
	if err != nil {
		t.Fatalf("a fully bound supported entry must parse: %v", err)
	}
	if err := compileSchema(t).Validate(supportedMap(t)); err != nil {
		t.Fatalf("schema refuses a fully bound supported entry: %v", err)
	}
	supported := 0
	for _, e := range reg.Harnesses {
		if e.Gateway.Status != GatewaySupported {
			continue
		}
		supported++
		g := e.Gateway
		for name, b := range map[string]Binding{"base_url": g.BaseURL, "api_key": g.APIKey} {
			if b.Kind != BindingEnv && b.Kind != BindingTemplate {
				t.Errorf("%s: supported but %s is %q", e.ID, name, b.Kind)
			}
		}
		if len(g.Models) == 0 {
			t.Errorf("%s: supported but binds no model variable", e.ID)
		}
		for _, m := range g.Models {
			if m.Binding.Kind != BindingEnv && m.Binding.Kind != BindingTemplate {
				t.Errorf("%s: model %s is unbound", e.ID, m.Role)
			}
		}
	}
	if supported != 1 {
		t.Fatalf("fixture has %d supported entries, want 1", supported)
	}
}

// No entry ships as supported until a gateway run has been observed. Flip an
// entry in the change that records that run, together with this test.
func TestNoShippedEntryIsSupportedYet(t *testing.T) {
	reg, _ := Default()
	for _, e := range reg.Harnesses {
		if e.Gateway.Status == GatewaySupported {
			t.Errorf("%s is supported without an observed gateway run", e.ID)
		}
	}
}

func TestDefaultReturnsIndependentCopies(t *testing.T) {
	a, _ := Default()
	a.Harnesses[0].ID = "mutated"
	a.Harnesses[0].Gateway.Models = nil
	b, _ := Default()
	if b.Harnesses[0].ID == "mutated" || len(b.Harnesses[0].Gateway.Models) == 0 {
		t.Fatal("Default shares state between callers")
	}
}

func TestClaudeListsEveryModelVariable(t *testing.T) {
	reg, _ := Default()
	e, ok := reg.Lookup("claude")
	if !ok {
		t.Fatal("no claude entry")
	}
	got := map[string]bool{}
	for _, m := range e.Gateway.Models {
		if m.Binding.Kind != BindingEnv {
			t.Errorf("claude model %s is not an env binding", m.Role)
		}
		got[m.Binding.Name] = true
	}
	for _, want := range []string{
		"ANTHROPIC_MODEL", "ANTHROPIC_SMALL_FAST_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL",
		"ANTHROPIC_DEFAULT_SONNET_MODEL", "ANTHROPIC_DEFAULT_OPUS_MODEL",
		"ANTHROPIC_DEFAULT_FABLE_MODEL", "CLAUDE_CODE_SUBAGENT_MODEL", "ANTHROPIC_DEFAULT_MODEL",
		"CLAUDE_CODE_WORKFLOW_SUBAGENT_MODEL", "CLAUDE_CODE_AUTO_MODE_MODEL", "CLAUDE_CODE_BG_CLASSIFIER_MODEL",
		"CLAUDE_CODE_USER_DELEGATED_SESSION_ANY_CHECK_MODEL",
	} {
		if !got[want] {
			t.Errorf("claude does not list %s", want)
		}
	}
	if e.Wire != WireAnthropicMessages {
		t.Errorf("claude wire = %s", e.Wire)
	}
}

func TestCodexGatewayUnsupported(t *testing.T) {
	reg, _ := Default()
	e, ok := reg.Lookup("codex")
	if !ok {
		t.Fatal("no codex entry")
	}
	if e.Gateway.Status != GatewayUnsupported || e.Wire != WireOpenAIResponses {
		t.Fatalf("codex gateway=%s wire=%s", e.Gateway.Status, e.Wire)
	}
}

func TestLookupResolvesAliases(t *testing.T) {
	reg, _ := Default()
	for name, want := range map[string]string{"claude-code": "claude", "Claude": "claude", " qwen-code ": "qwen", "pi": "pi"} {
		e, ok := reg.Lookup(name)
		if !ok || e.ID != want {
			t.Errorf("Lookup(%q) = %v, %v; want %s", name, e, ok, want)
		}
	}
	if _, ok := reg.Lookup("nope"); ok {
		t.Error("unknown name resolved")
	}
}

func TestEveryEntryHasATransportAndNoArgvInData(t *testing.T) {
	reg, _ := Default()
	for _, e := range reg.Harnesses {
		if _, ok := TransportArgs(e.Headless); !ok {
			t.Errorf("%s: transport %q has no argv in the code table", e.ID, e.Headless)
		}
	}
	a, _ := TransportArgs("opencode_run")
	a[0] = "mutated"
	if b, _ := TransportArgs("opencode_run"); b[0] == "mutated" {
		t.Error("TransportArgs exposes the table")
	}
	if len(TransportIDs()) != len(transportArgs) {
		t.Error("TransportIDs is incomplete")
	}
}

func TestVerifyPaths(t *testing.T) {
	reg, _ := Default()
	e, _ := reg.Lookup("pi")
	paths := strings.Join(e.VerifyPaths(), ",")
	for _, want := range []string{"session_transport", "gateway.api_key.kind", "instructions.reads[]", "signals.crash.source"} {
		if !strings.Contains(paths, want) {
			t.Errorf("pi VerifyPaths missing %q in %s", want, paths)
		}
	}
	if e.VerifyStatus() != VerifyStatusNeedVerify {
		t.Error("pi should need verification")
	}
	clean := Entry{ID: "x"}
	if clean.VerifyStatus() != VerifyStatusVerified {
		t.Error("an entry with no VERIFY is verified")
	}
	// A supported entry never carries VERIFY in the fields the runner needs.
	for _, e := range reg.Harnesses {
		if e.Gateway.Status != GatewaySupported {
			continue
		}
		for _, p := range e.VerifyPaths() {
			if strings.HasPrefix(p, "gateway.base_url") || strings.HasPrefix(p, "gateway.api_key") || strings.HasPrefix(p, "gateway.models") {
				t.Errorf("%s: supported entry has VERIFY at %s", e.ID, p)
			}
		}
	}
}

// The registry is a public file of generic facts. It must name no host, user,
// home path, key or provider.
func TestEmbeddedRegistryHasNoPrivateDetails(t *testing.T) {
	forbidden := []*regexp.Regexp{
		regexp.MustCompile(`/home/|/Users/|/root|~/|C:\\`),
		regexp.MustCompile(`(?i)\b[a-z0-9-]+\.(com|dev|ai|net|org|io|internal|local|lan)\b`),
		regexp.MustCompile(`\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b`),
		regexp.MustCompile(`(sk-|act_|ghp_|tskey|AKIA|xox[bp]-|eyJ)[A-Za-z0-9]`),
		regexp.MustCompile(`(?i)token|secret|password|bearer`),
		regexp.MustCompile(`[^\x00-\x7f]`),
	}
	data := string(EmbeddedJSON())
	for _, re := range forbidden {
		if loc := re.FindStringIndex(data); loc != nil {
			t.Errorf("registry matches %s at %q", re, data[loc[0]:loc[1]])
		}
	}
}

// A well-formed observed signal, and empty lists where a list may be empty, are
// accepted by Parse and the schema alike (citadel-cli#2228).
func TestParseAndSchemaAcceptObservedSignalsAndEmptyLists(t *testing.T) {
	schema := compileSchema(t)
	for name, edit := range map[string]func(m map[string]any){
		"exit codes only": func(m map[string]any) {
			harnessAt(m, 0)["signals"].(map[string]any)["crash"] = map[string]any{"source": "observed", "exit_codes": []any{1}}
		},
		"patterns only": func(m map[string]any) {
			harnessAt(m, 0)["signals"].(map[string]any)["crash"] = map[string]any{"source": "observed", "stderr_patterns": []any{`(?i)rate limit`}}
		},
		"codes and an empty pattern list": func(m map[string]any) {
			harnessAt(m, 0)["signals"].(map[string]any)["crash"] = map[string]any{"source": "observed", "exit_codes": []any{2}, "stderr_patterns": []any{}}
		},
		"empty aliases and tested versions": func(m map[string]any) {
			harnessAt(m, 0)["aliases"] = []any{}
			harnessAt(m, 0)["tested_versions"] = []any{}
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := embeddedMap(t)
			edit(m)
			data, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Parse(data); err != nil {
				t.Fatalf("Parse refused: %v", err)
			}
			var generic any
			_ = json.Unmarshal(data, &generic)
			if err := schema.Validate(generic); err != nil {
				t.Fatalf("schema refused: %v", err)
			}
		})
	}
}
