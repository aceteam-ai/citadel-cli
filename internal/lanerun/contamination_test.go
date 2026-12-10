package lanerun

import (
	"strings"
	"testing"
)

func contamKinds(fs []ContaminationFinding) map[ContaminationKind]int {
	out := map[ContaminationKind]int{}
	for _, f := range fs {
		out[f.Kind]++
	}
	return out
}

func TestScanHarnessLogFindsFetchesClonesAndForgeURLs(t *testing.T) {
	for name, c := range map[string]struct {
		line string
		kind ContaminationKind
	}{
		"git clone":       {"$ git clone https://example.org/repo.git", ContamGitFetch},
		"git fetch":       {"running git fetch origin", ContamGitFetch},
		"git with a flag": {"git -C /tmp/x pull", ContamGitFetch},
		"forge url":       {"see https://github.com/some/repo/commit/abc", ContamForgeURL},
		"raw forge url":   {"fetch https://raw.githubusercontent.com/o/r/main/x.go", ContamForgeURL},
		"forge ssh":       {"git@gitlab.com:o/r.git", ContamForgeURL},
		"curl":            {"+ curl -sL https://example.org/patch.diff", ContamHTTPFetch},
		"wget":            {"wget http://x/y", ContamHTTPFetch},
		"go get":          {"go get example.org/mod@latest", ContamPackageFetch},
		"pip install":     {"pip install requests", ContamPackageFetch},
		"uv add":          {"uv add httpx", ContamPackageFetch},
		"npm install":     {"npm install left-pad", ContamPackageFetch},
		"go mod download": {"go mod download", ContamPackageFetch},
	} {
		got := ScanHarnessLog([]byte("ordinary line\n"+c.line+"\nanother line\n"), false)
		if contamKinds(got)[c.kind] == 0 {
			t.Fatalf("%s: not found (%v)", name, got)
		}
		if got[0].Line != 2 {
			t.Fatalf("%s: wrong line %d", name, got[0].Line)
		}
	}
}

func TestScanHarnessLogLeavesOrdinaryWorkAlone(t *testing.T) {
	log := "go test ./...\nok example.test/x 0.01s\nimport \"github.com/aceteam-ai/citadel-cli/internal/x\"\ngit diff\ngit status\ngit log --oneline\nuv run pytest\nthe curling stone\n"
	if got := ScanHarnessLog([]byte(log), false); len(got) != 0 {
		t.Fatalf("false positive: %v", got)
	}
}

func TestScanHarnessLogRecordsKindsAndLinesNeverText(t *testing.T) {
	got := ScanHarnessLog([]byte("git clone https://github.com/secret-owner/secret-repo\n"), false)
	for _, f := range got {
		if strings.Contains(string(f.Kind), "secret") {
			t.Fatal("a finding carries text")
		}
	}
	if contamKinds(got)[ContamGitFetch] != 1 || contamKinds(got)[ContamForgeURL] != 1 {
		t.Fatalf("findings: %v", got)
	}
}

func TestScanHarnessLogTreatsATruncatedLogAsSuspect(t *testing.T) {
	got := ScanHarnessLog([]byte("fine\n"), true)
	if len(got) != 1 || got[0].Kind != ContamLogTruncated {
		t.Fatalf("findings: %v", got)
	}
}

func TestScanHarnessLogBoundsItsFindings(t *testing.T) {
	got := ScanHarnessLog([]byte(strings.Repeat("git clone x\n", 1000)), false)
	if len(got) > maxContaminationFindings {
		t.Fatalf("%d findings", len(got))
	}
}
