package lanerun

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Limits on a task spec. A spec is operator data, but it is still bounded and
// strictly shaped: it can name tests and files, never a command.
const (
	TaskSpecVersion   = 1
	MaxTaskSpecBytes  = 4 << 20
	maxKeyTests       = 64
	maxKeyTestBytes   = 256 << 10
	maxTestIDs        = 5000
	maxTestIDLen      = 300
	maxSpecTargets    = 64
	maxFixPatchBytes  = ceilPatchBytes
	maxIssueTextBytes = maxTaskBytes
)

// KeyTest is one test file taken from the real fix. Its content is written over
// whatever the candidate has at the same path.
type KeyTest struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// TaskSpec is one solved task, or the live-work subset of one.
//
// It carries data only. The test command, the setup command, the target
// selection and the offline setting all come from the lane profile's closed
// toolchain table; a field that tries to carry any of them is refused when the
// spec is parsed, because no such field exists.
type TaskSpec struct {
	Version int `json:"version"`
	// Base is the full commit id the task starts from.
	Base string `json:"base"`
	// IssueText is the issue as filed.
	IssueText string `json:"issue_text"`
	// Targets are the packages (Go) or test files (Python) to run, in the form
	// the toolchain adapter accepts. Targets the candidate's own change selects
	// are added to them.
	Targets []string `json:"targets,omitempty"`
	// KeyTests are test files from the real fix.
	KeyTests []KeyTest `json:"key_tests,omitempty"`
	// F2P are tests that must fail at the base with the key tests applied and
	// pass at the fix. P2P are tests that pass at the base.
	F2P []string `json:"f2p,omitempty"`
	P2P []string `json:"p2p,omitempty"`
	// FixPatch is the source part of the real fix (everything but the key
	// tests). Only validation reads it, and the footprint diagnostic.
	FixPatch string `json:"fix_patch,omitempty"`
}

var commandishKeys = map[string]bool{
	"test_command": true, "command": true, "commands": true, "cmd": true, "setup": true, "setup_command": true,
	"run": true, "script": true, "shell": true, "toolchain": true, "test_cmd": true, "argv": true, "offline": true,
}

// ParseTaskSpec strictly parses one task spec. Unknown fields, repeated fields,
// trailing data and a wrong version are refused with a fixed message that never
// echoes spec content.
func ParseTaskSpec(raw []byte) (*TaskSpec, error) {
	bad := func(detail string) (*TaskSpec, error) { return nil, refuse(ReasonTaskInvalid, detail) }
	if len(raw) == 0 || len(raw) > MaxTaskSpecBytes || !utf8.Valid(raw) {
		return bad("task spec is empty, too large or not UTF-8")
	}
	if dup, cmd := topLevelKeyProblems(raw); dup {
		return bad("task spec repeats a field")
	} else if cmd {
		return bad("a task spec cannot carry a command, a toolchain or an offline setting; the lane profile owns them")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var s TaskSpec
	if err := dec.Decode(&s); err != nil {
		return bad("task spec has an unknown field or the wrong shape")
	}
	if _, err := dec.Token(); err != io.EOF {
		return bad("task spec has trailing data")
	}
	if s.Version != TaskSpecVersion {
		return bad("task spec version is not supported")
	}
	if !commitPattern.MatchString(s.Base) {
		return bad("base must be a full commit id")
	}
	if s.IssueText == "" || len(s.IssueText) > maxIssueTextBytes || strings.ContainsRune(s.IssueText, 0) {
		return bad("issue text is empty or too large")
	}
	if len(s.FixPatch) > maxFixPatchBytes || strings.ContainsRune(s.FixPatch, 0) {
		return bad("fix patch is too large")
	}
	return &s, nil
}

// topLevelKeyProblems scans the top-level object keys: a repeated key, and a key
// that names a command, a toolchain or the offline setting. Both are reported
// without echoing a key.
func topLevelKeyProblems(raw []byte) (duplicate, command bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return false, false
	}
	seen := map[string]bool{}
	for dec.More() {
		t, err := dec.Token()
		key, ok := t.(string)
		if err != nil || !ok {
			return false, false
		}
		if seen[key] {
			duplicate = true
		}
		seen[key] = true
		if commandishKeys[strings.ToLower(key)] {
			command = true
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return duplicate, command
		}
	}
	return duplicate, command
}

// check validates everything that depends on the toolchain adapter: targets,
// key test paths and test ids. It is the one place those are admitted, so a
// target can never start with "-" and a key test can never be a source file.
func (s *TaskSpec) check(ad adapter) *Refusal {
	bad := func(detail string) *Refusal { return refuse(ReasonTaskInvalid, detail) }
	if len(s.Targets) > maxSpecTargets {
		return bad("too many targets")
	}
	for _, t := range s.Targets {
		if !ad.validTarget(t) {
			return bad("a target is not valid for the toolchain")
		}
	}
	if len(s.KeyTests) > maxKeyTests {
		return bad("too many key tests")
	}
	seen := map[string]bool{}
	locks := ad.lockFiles()
	for _, k := range s.KeyTests {
		if !cleanRelPath(k.Path) || !pathChars.MatchString(k.Path) || seen[strings.ToLower(k.Path)] || !ad.isTestFile(k.Path) ||
			matchesProtected(alwaysProtected, k.Path) || matchesProtected(lockPatterns(locks), k.Path) ||
			len(k.Content) > maxKeyTestBytes || strings.ContainsRune(k.Content, 0) {
			return bad("a key test is not a test file, repeats a path or is too large")
		}
		seen[strings.ToLower(k.Path)] = true
	}
	ids := map[string]bool{}
	for _, list := range [][]string{s.F2P, s.P2P} {
		if len(list) > maxTestIDs {
			return bad("too many test ids")
		}
		for _, id := range list {
			if !validPlainID(id) || !ad.validTestID(id) || ids[id] {
				return bad("a test id is malformed or repeated")
			}
			ids[id] = true
		}
	}
	return nil
}

// requireKeyed is what scoring against an answer key needs on top of check: an
// empty f2p list would make "every f2p and p2p test passes" vacuously true.
func (s *TaskSpec) requireKeyed() *Refusal {
	if len(s.F2P) == 0 || len(s.Targets) == 0 {
		return refuse(ReasonTaskInvalid, "scoring against a key needs f2p tests and targets")
	}
	return nil
}

func validPlainID(id string) bool {
	return id != "" && len(id) <= maxTestIDLen && utf8.ValidString(id) && !strings.ContainsFunc(id, unicode.IsControl)
}

// lockPatterns turns lock file names into protected-path patterns that match at
// any depth.
func lockPatterns(names []string) []string {
	out := make([]string, 0, len(names))
	for _, n := range names {
		out = append(out, "**/"+n)
	}
	return out
}
