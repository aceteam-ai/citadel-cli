//go:build linux

package laneop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLaneLabelFromPaneRootEnvironment(t *testing.T) {
	cases := []struct {
		name string
		env  string
		want string
		ok   bool
	}{
		{"valid", "HOME=/tmp\x00ACETEAM_SESSION_NAME=lane-a\x00", "lane-a", true},
		{"missing", "HOME=/tmp\x00", "", false},
		{"duplicate", "ACETEAM_SESSION_NAME=lane-a\x00ACETEAM_SESSION_NAME=lane-b\x00", "", false},
		{"bad label", "ACETEAM_SESSION_NAME=Lane A\x00", "Lane A", false},
		{"unterminated", "ACETEAM_SESSION_NAME=lane-a", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := laneLabelFromEnviron([]byte(tc.env))
			if got != tc.want || ok != tc.ok {
				t.Fatalf("label=%q ok=%v, want %q %v", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestBindProofRequiresReadablePtraceScope(t *testing.T) {
	for _, tc := range []struct {
		value string
		safe  bool
	}{
		{"0\n", false}, {"1\n", true}, {"2\n", true}, {"3\n", true}, {"", false}, {"0garbage", false},
	} {
		if got := safePtraceScope([]byte(tc.value)); got != tc.safe {
			t.Errorf("scope %q safe=%v, want %v", tc.value, got, tc.safe)
		}
	}
}

func TestBindProofClassifiesWrapperAndNestedHarnesses(t *testing.T) {
	observed := map[int]procIdentity{
		10: {parent: 20, start: "100"},
		20: {parent: 30, start: "200"},
		30: {parent: 40, start: "300"},
	}
	for _, tc := range []struct {
		name    string
		matches []harnessCandidate
		ok      bool
	}{
		{"single", []harnessCandidate{{pid: 10, kind: "codex"}}, true},
		{"script wrapper with native child", []harnessCandidate{{pid: 10, kind: "codex"}, {pid: 20, kind: "codex", script: true}}, true},
		{"nested native", []harnessCandidate{{pid: 10, kind: "codex"}, {pid: 20, kind: "codex"}}, false},
		{"nested script", []harnessCandidate{{pid: 10, kind: "codex", script: true}, {pid: 20, kind: "codex", script: true}}, false},
		{"native parent and script child", []harnessCandidate{{pid: 10, kind: "codex", script: true}, {pid: 20, kind: "codex"}}, false},
		{"separated pair", []harnessCandidate{{pid: 10, kind: "codex"}, {pid: 30, kind: "codex", script: true}}, false},
		{"different harness", []harnessCandidate{{pid: 10, kind: "codex"}, {pid: 20, kind: "claude-code", script: true}}, false},
		{"three matches", []harnessCandidate{{pid: 10, kind: "codex"}, {pid: 20, kind: "codex", script: true}, {pid: 30, kind: "codex"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, ok := selectHarness(tc.matches, observed)
			if ok != tc.ok {
				t.Fatalf("selected=%v, want %v", ok, tc.ok)
			}
		})
	}
}

func TestBindProofRequiresHarnessAndPaneRootLabelAgreement(t *testing.T) {
	root := t.TempDir()
	for _, pid := range []string{"10", "20"} {
		if err := os.Mkdir(filepath.Join(root, pid), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(pid, label string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, pid, "environ"), []byte("ACETEAM_SESSION_NAME="+label+"\x00"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("20", "lane-a")
	write("10", "lane-b")
	matches := []harnessCandidate{{pid: 10, kind: "codex"}}
	if _, ok := matchingLaneLabels(root, 20, matches); ok {
		t.Fatal("harness with an overriding lane label accepted")
	}
	write("10", "lane-a")
	if label, ok := matchingLaneLabels(root, 20, matches); !ok || label != "lane-a" {
		t.Fatalf("matching label=%q ok=%v", label, ok)
	}
	if err := os.Remove(filepath.Join(root, "10", "environ")); err != nil {
		t.Fatal(err)
	}
	if label, ok := matchingLaneLabels(root, 20, matches); !ok || label != "lane-a" {
		t.Fatal("unreadable optional harness environment refused")
	}
	write("10", "lane-a")
	if err := os.WriteFile(filepath.Join(root, "10", "environ"), []byte("ACETEAM_SESSION_NAME=lane-a\x00"+strings.Repeat("x", maxPaneEnvironmentBytes)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok := matchingLaneLabels(root, 20, matches); ok {
		t.Fatal("oversized harness environment accepted")
	}
}
