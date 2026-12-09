package lanerun

import "sort"

// TargetsToken is the one placeholder a test command template may carry. The
// consumer (citadel lane score, #2206) replaces it with the packages or files
// its target rule selects; nothing from a profile, task or patch reaches it.
const TargetsToken = "{targets}"

// Toolchain is one row of the closed toolchain table. A repository profile names
// a row by id and can say nothing else about commands: the setup argv, the test
// command template and the target selection rule are code, so a profile (data
// supplied by a platform or an operator) can never declare a command.
//
// This package owns the table and its digest. The setup and test rows are
// executed only by the validation and scoring code (score.go), through the
// toolchain adapter of the same id.
type Toolchain struct {
	ID string `json:"id"`
	// SetupArgv builds the checkout from its lock file.
	SetupArgv []string `json:"setup_argv"`
	// TestTemplate is the test command with TargetsToken where targets go.
	TestTemplate []string `json:"test_template"`
	// TargetRule names the code that selects test targets for a patch.
	TargetRule string `json:"target_rule"`
	// ResultArgs make the test command print one machine-readable record per
	// test, which the scoring adapter parses. They are placed immediately before
	// the targets, and end with "--" where the tool would otherwise read a
	// target as an option.
	ResultArgs []string `json:"result_args"`
	// OfflineArgs and OfflineEnv are applied when the profile's repo block says
	// offline, so a pre-warmed cache is the only source.
	OfflineArgs []string `json:"offline_args"`
	OfflineEnv  []string `json:"offline_env"`
}

// toolchainTable is the closed list of toolchain ids.
var toolchainTable = map[string]Toolchain{
	"go": {
		ID:           "go",
		SetupArgv:    []string{"go", "mod", "download"},
		TestTemplate: []string{"go", "test", "-race", "-count=1", TargetsToken},
		ResultArgs:   []string{"-json"},
		TargetRule:   "go_changed_packages",
		OfflineEnv:   []string{"GOPROXY=off", "GOFLAGS=-mod=readonly", "GOTOOLCHAIN=local"},
	},
	"python_uv": {
		ID:           "python_uv",
		SetupArgv:    []string{"uv", "sync", "--frozen"},
		TestTemplate: []string{"uv", "run", "--frozen", "pytest", TargetsToken},
		ResultArgs:   []string{"-q", "-rA", "-p", "no:cacheprovider", "--"},
		TargetRule:   "python_changed_tests",
		OfflineArgs:  []string{"--offline"},
		OfflineEnv:   []string{"UV_OFFLINE=1"},
	},
}

// ToolchainIDs returns the closed list of toolchain ids, sorted.
func ToolchainIDs() []string {
	ids := make([]string, 0, len(toolchainTable))
	for id := range toolchainTable {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// LookupToolchain returns a copy of the table row for id.
func LookupToolchain(id string) (Toolchain, bool) {
	t, ok := toolchainTable[id]
	if !ok {
		return Toolchain{}, false
	}
	t.SetupArgv = append([]string(nil), t.SetupArgv...)
	t.TestTemplate = append([]string(nil), t.TestTemplate...)
	t.ResultArgs = append([]string(nil), t.ResultArgs...)
	t.OfflineArgs = append([]string(nil), t.OfflineArgs...)
	t.OfflineEnv = append([]string(nil), t.OfflineEnv...)
	return t, true
}
