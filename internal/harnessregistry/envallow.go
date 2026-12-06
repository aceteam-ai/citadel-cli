package harnessregistry

import "sort"

// envClass is the job an environment variable does for a harness. A name is
// allowed only for the class it is documented for, so a variable that is fine
// as a base URL is still refused as, say, an instruction switch.
type envClass string

const (
	classBaseURL       envClass = "base_url"
	classAPIKey        envClass = "api_key"
	classModel         envClass = "model"
	classTrace         envClass = "trace_header"
	classConfigDir     envClass = "config_dir"
	classAutoupdate    envClass = "disable_autoupdate"
	classProjectConfig envClass = "disable_project_config"
	classInstructions  envClass = "instructions_disable"
)

// allowedEnv is the closed table of environment variable names data may bind,
// per harness id and class. It is an allowlist on purpose: a denylist cannot
// name every variable that changes what runs (proxy, CA bundle, git command,
// editor, shell hook, Electron and Windows command-interpreter variables) or
// where traffic goes. A harness with no row, or a class with no names, cannot
// bind an env variable for that job. A new name is a code change reviewed with
// the runner that renders it.
var allowedEnv = map[string]map[envClass][]string{
	"opencode": {
		classProjectConfig: {"OPENCODE_DISABLE_PROJECT_CONFIG"},
		classAutoupdate:    {"OPENCODE_DISABLE_AUTOUPDATE"},
		classInstructions:  {"OPENCODE_DISABLE_CLAUDE_CODE"},
	},
	"qwen": {
		classBaseURL: {"OPENAI_BASE_URL"},
		classAPIKey:  {"OPENAI_API_KEY"},
		classModel:   {"OPENAI_MODEL"},
	},
	"pi": {},
	// antigravity authenticates with its own seat and binds no gateway or
	// isolation variable: no name was observed, so none is allowed.
	"antigravity": {},
	"claude": {
		classBaseURL: {"ANTHROPIC_BASE_URL"},
		classAPIKey:  {"ANTHROPIC_API_KEY"},
		classTrace:   {"ANTHROPIC_CUSTOM_HEADERS"},
		classModel: {
			"ANTHROPIC_MODEL", "ANTHROPIC_SMALL_FAST_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL",
			"ANTHROPIC_DEFAULT_SONNET_MODEL", "ANTHROPIC_DEFAULT_OPUS_MODEL", "ANTHROPIC_DEFAULT_FABLE_MODEL",
			"CLAUDE_CODE_SUBAGENT_MODEL", "ANTHROPIC_DEFAULT_MODEL", "CLAUDE_CODE_WORKFLOW_SUBAGENT_MODEL",
			"CLAUDE_CODE_AUTO_MODE_MODEL", "CLAUDE_CODE_BG_CLASSIFIER_MODEL",
			"CLAUDE_CODE_USER_DELEGATED_SESSION_ANY_CHECK_MODEL",
		},
		classConfigDir:  {"CLAUDE_CONFIG_DIR"},
		classAutoupdate: {"DISABLE_AUTOUPDATER"},
	},
	"codex": {
		classConfigDir: {"CODEX_HOME"},
	},
}

// envAllowed reports whether name may be bound for class by harness id.
func envAllowed(id string, class envClass, name string) bool {
	for _, n := range allowedEnv[id][class] {
		if n == name {
			return true
		}
	}
	return false
}

// envNamesForClass is the union of the allowed names for one class across all
// harnesses, sorted. The JSON schema enumerates exactly this set; a test keeps
// the two in step.
func envNamesForClass(class envClass) []string {
	seen := map[string]bool{}
	for _, byClass := range allowedEnv {
		for _, n := range byClass[class] {
			seen[n] = true
		}
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
