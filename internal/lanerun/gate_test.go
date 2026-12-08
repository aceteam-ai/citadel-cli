package lanerun

import (
	"os"
	"os/user"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

func kinds(fs []GateFinding) map[GateKind]int {
	m := map[GateKind]int{}
	for _, f := range fs {
		m[f.Kind]++
	}
	return m
}

func baseGate() GateConfig {
	return GateConfig{ProtectedPaths: []string{".github/**", "go.mod", "**/*.sum"},
		MaxPatchBytes: 4096, MaxChangedFiles: 5, MaxReportBytes: 1024}
}

func fileFacts(paths ...string) PatchFacts {
	var f []ChangedFile
	for _, p := range paths {
		f = append(f, ChangedFile{Path: p, OldMode: "100644", NewMode: "100644"})
	}
	return PatchFacts{Files: f, Size: 100}
}

func TestGateCleanOutputPasses(t *testing.T) {
	p := fileFacts("internal/x/x.go")
	p.Added = []AddedLine{{Path: "internal/x/x.go", Line: 3, Text: "func Add(a, b int) int { return a + b }"}}
	if got := EvaluateGate(baseGate(), p, []byte("# Report\nAdded Add.\n")); len(got) != 0 {
		t.Fatalf("clean output refused: %+v", got)
	}
}

func TestGateProtectedPaths(t *testing.T) {
	for _, path := range []string{
		"go.mod", "GO.MOD", ".github/workflows/ci.yml", ".GitHub/x", "sub/dir/go.sum", "go.sum", ".gitmodules", ".gitattributes",
		".git/config", ".lane/TASK.md", "pkg/.gitattributes", "a/b/.gitmodules", "sub/.git/config",
	} {
		got := EvaluateGate(baseGate(), fileFacts(path), nil)
		if kinds(got)[GateProtectedPath] != 1 || got[0].Path != path {
			t.Errorf("%s was not refused: %+v", path, got)
		}
	}
	for _, path := range []string{"sub/go.mod", "internal/gomod.go", "githubx/y", "docs/.github-notes.md"} {
		if got := EvaluateGate(baseGate(), fileFacts(path), nil); len(got) != 0 {
			t.Errorf("%s was refused: %+v", path, got)
		}
	}
}

func TestGateSizeAndFileCaps(t *testing.T) {
	p := fileFacts("a", "b", "c", "d", "e", "f")
	p.Size = 4097
	got := kinds(EvaluateGate(baseGate(), p, nil))
	if got[GatePatchTooLarge] != 1 || got[GateTooManyFiles] != 1 {
		t.Fatalf("caps: %v", got)
	}
	big := make([]byte, 1025)
	if kinds(EvaluateGate(baseGate(), fileFacts("a"), big))[GateReportTooBig] != 1 {
		t.Fatal("oversized report passed")
	}
}

func TestGateSecretInAddedLineAndReport(t *testing.T) {
	secret := "token = ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	p := fileFacts("main.go")
	p.Added = []AddedLine{{Path: "main.go", Line: 7, Text: secret}}
	got := EvaluateGate(baseGate(), p, nil)
	if len(got) != 1 || got[0] != (GateFinding{Kind: GateSecret, Path: "main.go", Line: 7}) {
		t.Fatalf("added line: %+v", got)
	}
	got = EvaluateGate(baseGate(), fileFacts("main.go"), []byte("fine\n"+secret+"\n"))
	if len(got) != 1 || got[0] != (GateFinding{Kind: GateSecret, Path: "REPORT.md", Line: 2}) {
		t.Fatalf("report: %+v", got)
	}
	for _, f := range got {
		if strings.Contains(f.Path, "ghp_") {
			t.Fatal("a finding carries matched text")
		}
	}
}

func TestGatePublicDetailPatternsAndLiterals(t *testing.T) {
	// Addresses and paths are assembled at run time so this file carries no
	// literal private-range address.
	cases := []string{
		"see /home/" + "someone/project", "C:\\Users\\" + "someone\\x", "ssh 10." + "1.2.3", "node at 192." + "168.1.20",
		"mesh 100." + "64.0.7", "host box." + "internal", "mail person@corp-mail.org", "path /Users/" + "dev/code",
	}
	for _, c := range cases {
		p := fileFacts("a.md")
		p.Added = []AddedLine{{Path: "a.md", Line: 1, Text: c}}
		if kinds(EvaluateGate(baseGate(), p, nil))[GatePublicDetail] != 1 {
			t.Errorf("%q was not refused", c)
		}
	}
	for _, c := range []string{"contact a@example.com", "go 1.24.0", "see https://example.test/x", "version 100.0.1", "x.y.z"} {
		p := fileFacts("a.md")
		p.Added = []AddedLine{{Path: "a.md", Line: 1, Text: c}}
		if got := EvaluateGate(baseGate(), p, nil); len(got) != 0 {
			t.Errorf("%q was refused: %+v", c, got)
		}
	}
	cfg := baseGate()
	cfg.Literals = []string{"hostlit-9"}
	if kinds(EvaluateGate(cfg, fileFacts("a"), []byte("it ran on hostlit-9 today")))[GatePublicDetail] != 1 {
		t.Fatal("a runner literal in the report passed")
	}
	cfg.Literals = []string{"hostlit-9"}
	if len(EvaluateGate(cfg, fileFacts("a"), []byte("it ran on hostlit-95 and xhostlit-9"))) != 0 {
		t.Fatal("a literal matched inside a longer word")
	}
	cfg.Literals = []string{"ab"} // too short to be a useful literal
	if len(EvaluateGate(cfg, fileFacts("a"), []byte("ab cd"))) != 0 {
		t.Fatal("a two-character literal refused ordinary text")
	}
}

func TestGateRunnerIdentityLiteralsCoverHostUserHome(t *testing.T) {
	lits := HostLiterals()
	host, _ := os.Hostname()
	if host != "" && len(host) >= 3 && !contains(lits, host) {
		t.Fatal("hostname missing from literals")
	}
	if u, err := user.Current(); err == nil && len(u.Username) >= 3 && !contains(lits, u.Username) {
		t.Fatal("user name missing from literals")
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func TestGateSpecialAndBinaryAndInvalid(t *testing.T) {
	p := PatchFacts{Files: []ChangedFile{
		{Path: "link", NewMode: "120000"}, {Path: "sub", NewMode: "160000"}, {Path: "img.png", NewMode: "100644", Binary: true},
		{Path: "../escape", NewMode: "100644"}, {Path: "/abs", NewMode: "100644"},
	}}
	got := kinds(EvaluateGate(baseGate(), p, nil))
	if got[GateSpecialFile] != 2 || got[GateBinaryChange] != 1 || got[GateInvalidPath] != 2 {
		t.Fatalf("%v", got)
	}
	if kinds(EvaluateGate(baseGate(), PatchFacts{Invalid: true}, nil))[GatePatchUnread] != 1 {
		t.Fatal("an unparseable patch passed")
	}
}

func TestParseDiffAttributesAddedLinesByHunkCounts(t *testing.T) {
	diff := "diff --git a/f.go b/f.go\n--- a/f.go\n+++ b/f.go\n@@ -1,2 +1,3 @@\n ctx\n+++ b/evil\n+added two\n ctx2\n" +
		"diff --git a/new.txt b/new.txt\nnew file mode 100644\n--- /dev/null\n+++ b/new.txt\n@@ -0,0 +1 @@\n+hello\n\\ No newline at end of file\n" +
		"diff --git a/gone b/gone\ndeleted file mode 100644\n--- a/gone\n+++ /dev/null\n@@ -1 +0,0 @@\n-bye\n"
	meta := []ChangedFile{{Path: "f.go"}, {Path: "new.txt"}, {Path: "gone"}}
	f := ParseDiff([]byte(diff), meta)
	if f.Invalid {
		t.Fatal("valid diff marked invalid")
	}
	want := []AddedLine{{"f.go", 2, "++ b/evil"}, {"f.go", 3, "added two"}, {"new.txt", 1, "hello"}}
	if len(f.Added) != len(want) {
		t.Fatalf("added = %+v", f.Added)
	}
	for i, w := range want {
		if f.Added[i] != w {
			t.Errorf("added[%d] = %+v, want %+v", i, f.Added[i], w)
		}
	}
}

func TestParseDiffMarksUnknownPathsAndTruncationInvalid(t *testing.T) {
	d := "--- a/x\n+++ b/x\n@@ -1 +1 @@\n-a\n+b\n"
	if !ParseDiff([]byte(d), []ChangedFile{{Path: "other"}}).Invalid {
		t.Fatal("a path outside the metadata list was accepted")
	}
	if !ParseDiff([]byte("--- a/x\n+++ b/x\n@@ -1,3 +1,3 @@\n-a\n"), []ChangedFile{{Path: "x"}}).Invalid {
		t.Fatal("a truncated hunk was accepted")
	}
}

func TestGateRefusesAFileThatBecomesExecutable(t *testing.T) {
	p := PatchFacts{Files: []ChangedFile{
		{Path: "run.sh", OldMode: "000000", NewMode: "100755"},
		{Path: "tool.sh", OldMode: "100644", NewMode: "100755"},
		{Path: "already.sh", OldMode: "100755", NewMode: "100755"},
		{Path: "plain.txt", OldMode: "000000", NewMode: "100644"},
	}}
	got := EvaluateGate(baseGate(), p, nil)
	if kinds(got)[GateModeChange] != 2 {
		t.Fatalf("%+v", got)
	}
}

func TestHostLiteralsIncludeThePlatformHomeResolver(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	want, err := platform.UserHomeDir()
	if err != nil || want == "" {
		t.Skip("no platform home")
	}
	if !contains(HostLiterals(), want) {
		t.Fatalf("the platform home %q is not among the host literals", want)
	}
}

func TestRedactFindingsNeverEchoesAHostDetailOrAnUncleanName(t *testing.T) {
	in := []GateFinding{
		{Kind: GateSpecialFile, Path: "pkg/ok"},
		{Kind: GateSpecialFile, Path: "pkg/hostlit-9"},
		{Kind: GateSpecialFile, Path: "../escape"},
		{Kind: GateModeChange},
	}
	out := RedactFindings([]string{"hostlit-9"}, in)
	for _, f := range out {
		if strings.Contains(f.Path, "hostlit") || strings.Contains(f.Path, "..") {
			t.Fatalf("finding echoes a name: %+v", f)
		}
	}
	if kinds(out)[GatePublicDetail] != 1 || kinds(out)[GateInvalidPath] != 1 || kinds(out)[GateSpecialFile] != 2 {
		t.Fatalf("%+v", out)
	}
}
