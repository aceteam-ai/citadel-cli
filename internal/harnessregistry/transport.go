package harnessregistry

import "sort"

// transportArgs is the code table that owns a headless transport's fixed argv
// prefix, keyed by the transport id a registry entry names. The registry never
// carries argv, so no data file (and no platform message) can declare a command.
// The lane runner (#2205) appends the per-run arguments it owns (prompt, model,
// approval mode); this table holds only the part that selects the one-shot mode.
//
// The qwen prefix is empty because that is what was observed: its prompt is a
// positional argument and approval mode is a runner-owned policy flag, not part
// of the transport. An empty prefix is a valid entry; absence is not.
//
// A transport id is closed: an entry naming an id that is not here is refused
// at parse time.
var transportArgs = map[string][]string{
	"opencode_run":             {"run"},
	"qwen_print":               {},
	"pi_print":                 {"-p"},
	"claude_print_stream_json": {"-p", "--output-format", "stream-json", "--verbose"},
	"codex_exec":               {"exec"},
	// antigravity_print selects the one-shot print mode of the Antigravity CLI.
	// Its help text reads "--print  Run a single prompt non-interactively and
	// print the response", which does not say whether the prompt is the flag's
	// value or a positional argument. A runner must therefore place the prompt
	// immediately after this prefix with no switch between them, and no runner
	// renders a seat entry yet (see lanerun.CheckRenderable).
	"antigravity_print": {"--print"},
}

// promptAdjacent lists the transports whose one-shot prompt must be the very
// next argument after the prefix, because the harness's help does not say
// whether the prompt is the flag's value or a positional argument. A runner
// that would put a flag or an approval argument between them must refuse
// instead (lanerun.Render does). Absence means no such requirement.
var promptAdjacent = map[string]bool{
	"antigravity_print": true,
}

// PromptMustFollowPrefix reports whether transport id requires the prompt to
// come immediately after its fixed prefix, with nothing between.
func PromptMustFollowPrefix(id string) bool { return promptAdjacent[id] }

// acpLaunchArgs is the code table of argv that starts a harness's ACP stdio
// server, keyed by the closed launch id an entry's acp declaration names. Like
// transportArgs it is code: no data file, platform message or task can add a
// word to it. Each row is the arguments after the binary and carries no value
// that comes from data.
var acpLaunchArgs = map[string][]string{
	"antigravity_acp": {"acp"},
}

// ACPLaunchIDs returns the known ACP launch ids, sorted.
func ACPLaunchIDs() []string {
	ids := make([]string, 0, len(acpLaunchArgs))
	for id := range acpLaunchArgs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// TransportIDs returns the known headless transport ids, sorted.
func TransportIDs() []string {
	ids := make([]string, 0, len(transportArgs))
	for id := range transportArgs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// TransportArgs returns a copy of the fixed argv prefix for a transport id.
func TransportArgs(id string) ([]string, bool) {
	a, ok := transportArgs[id]
	if !ok {
		return nil, false
	}
	return append([]string(nil), a...), true
}
