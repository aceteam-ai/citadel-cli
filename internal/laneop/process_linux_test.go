//go:build linux

package laneop

import (
	"strings"
	"testing"
)

func TestProcessTreeIdentityAndHarnessClassification(t *testing.T) {
	raw := []byte("42 (shell (worker)) S 10 " + strings.Repeat("0 ", 17) + "123\n")
	identity, ok := parseProcIdentity(raw)
	if !ok || identity.parent != 10 || identity.start != "123" {
		t.Fatalf("parsed identity: %+v, %v", identity, ok)
	}
	if _, ok := parseProcIdentity([]byte("malformed")); ok {
		t.Fatal("malformed process stat accepted")
	}
	for _, tc := range []struct {
		exe, harness string
		args         []string
		want         bool
	}{
		{"/opt/bin/codex", "codex", nil, true},
		{"/opt/bin/codex-dev", "codex", nil, true},
		{"/opt/bin/node", "codex", []string{"node", "codex"}, false},
		{"/opt/bin/claude", "claude-code", nil, true},
		{"/usr/bin/node", "claude-code", []string{"node", "/opt/claude-code/cli.js"}, true},
		{"/usr/bin/node", "claude-code", []string{"node", "/tmp/other.js", "--claude-code"}, false},
	} {
		if got := matchesHarness(tc.exe, tc.args, tc.harness); got != tc.want {
			t.Fatalf("matchesHarness(%q, %q) = %v, want %v", tc.exe, tc.harness, got, tc.want)
		}
	}
	entries := map[int]procIdentity{
		10: {parent: 1, start: "root"},
		20: {parent: 10, start: "shell"},
		30: {parent: 20, start: "harness"},
		40: {parent: 1, start: "foreign"},
	}
	read := func(pid int) (procIdentity, bool) { value, ok := entries[pid]; return value, ok }
	if !stableDescendantWith(10, 30, read) || stableDescendantWith(10, 40, read) {
		t.Fatal("process ancestry classification failed")
	}
	reads := 0
	changed := func(pid int) (procIdentity, bool) {
		reads++
		value, ok := entries[pid]
		if pid == 30 && reads > 3 {
			value.start = "reused"
		}
		return value, ok
	}
	if stableDescendantWith(10, 30, changed) {
		t.Fatal("reused process identity accepted")
	}
}
