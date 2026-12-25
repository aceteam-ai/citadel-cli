//go:build linux || darwin

package sessiontranscript

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	piDir      = ".pi/agent/sessions/--work-app--/"
	piStamp    = "2026-12-01T10-00-00-000Z"
	piOtherDir = ".pi/agent/sessions/--work-other--/"
)

func piName(id string) string { return piStamp + "_" + id + ".jsonl" }

// piCredentials are the files that sit beside the sessions directory or inside
// it. Each is made unreadable, so any attempt to open one fails the test.
func plantPiCredentials(t *testing.T, home string) {
	t.Helper()
	for _, rel := range []string{
		".pi/agent/auth.json", ".pi/agent/oauth.json", ".pi/agent/mcp-auth.json", ".pi/agent/models.json",
		".pi/agent/settings.json", ".pi/agent/mcp.json", ".pi/agent/crashes.json", ".pi/agent/pi-debug.log",
		".pi/agent/" + piName(testID),
		piDir + "auth.json", piDir + piName(testID) + ".bak",
		piDir + piName(testOtherID),
	} {
		if err := os.Chmod(put(t, home, rel, `{"access":"PLANTED-CRED"}`), 0); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTranscriptPiOpensOnlyTheNamedSession(t *testing.T) {
	home := t.TempDir()
	put(t, home, piDir+piName(testID), piSource(piUser(1, "mine")).String())
	plantPiCredentials(t, home)
	f, err := OpenSession(home, os.Getuid(), "pi", testID)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if got := tailText(t, f, "pi"); strings.Join(got, ",") != "mine" {
		t.Fatalf("read %v", got)
	}
	if _, err := OpenSession(home, os.Getuid(), "pi", "11111111-2222-4333-8444-000000000000"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing session: %v", err)
	}
	// Another harness does not reach the pi home, and pi does not reach theirs.
	for _, h := range []string{"claude", "qwen", "codex"} {
		if _, err := OpenSession(home, os.Getuid(), h, testID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s lookup reached the pi home: %v", h, err)
		}
	}
}

func TestTranscriptPiFindsTheFileByExactNameAnywhereUnderTheSessionsDirectory(t *testing.T) {
	home := t.TempDir()
	// The directory name keeps characters pi does not replace.
	odd := ".pi/agent/sessions/--work-my project (v2)--/"
	put(t, home, odd+piName(testID), piSource(piUser(1, "odd dir")).String())
	// Names that only look like the session: another id, the id as a suffix of a
	// longer name, a different extension, a name with no timestamp.
	for _, name := range []string{
		piStamp + "_x" + testID + ".jsonl",
		piStamp + "_" + testID + ".jsonl.bak",
		piStamp + "_" + testID + "x.jsonl",
		testID + ".jsonl",
		"2026-12-01T10:00:00.000Z_" + testID + ".jsonl",
	} {
		put(t, home, piOtherDir+name, `{"type":"session","version":3}`+"\n")
	}
	f, err := OpenSession(home, os.Getuid(), "pi", testID)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if got := tailText(t, f, "pi"); strings.Join(got, ",") != "odd dir" {
		t.Fatalf("read %v", got)
	}
}

func TestTranscriptPiRefusesCredentialAndNonSessionFiles(t *testing.T) {
	home := t.TempDir()
	put(t, home, piDir+piName(testID), piSource(piUser(1, "ok")).String())
	plantPiCredentials(t, home)
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, rel := range []string{
		".pi/agent/auth.json", ".pi/agent/oauth.json", ".pi/agent/mcp-auth.json", ".pi/agent/models.json", ".pi/agent/settings.json",
		".pi/agent/mcp.json", ".pi/agent/crashes.json", ".pi/agent/pi-debug.log",
		".pi/agent/sessions/auth.json",
		".pi/agent/" + piName(testID),
		".pi/agent/sessions/" + piName(testID),
		".pi/agent/sessions/--work-app--/auth.json",
		piDir + piName(testID) + ".bak",
		piDir + piName(testID) + "/extra",
		piDir + "nested/" + piName(testID),
		piDir + piName(testOtherID),
		".pi/agent/sessions/work-app/" + piName(testID),
		".pi/agent/sessions/--work-app/" + piName(testID),
		".pi/agent/sessions/../auth.json",
		".pi/agent/sessions/--work-app--/../../auth.json",
		".pi/agent/sessions/--work-app--/../--work-app--/" + piName(testID),
		".pi/agent/sessions/-/" + piName(testID),
		".pi/sessions/--work-app--/" + piName(testID),
		".pi/agent/session/--work-app--/" + piName(testID),
		".claude/projects/-work-app/" + testID + ".jsonl",
		".qwen/projects/-work-app/chats/" + testID + ".jsonl",
	} {
		if f, err := openAllowed(root, os.Getuid(), "pi", testID, rel); !errors.Is(err, ErrRefused) {
			if f != nil {
				f.Close()
			}
			t.Fatalf("%s not refused: %v", rel, err)
		}
	}
	// allowedRel accepts exactly the one shape.
	if !allowedRel("pi", testID, piDir+piName(testID)) {
		t.Fatal("the session file was refused")
	}
	if allowedRel("pi", testOtherID, piDir+piStamp+"_"+strings.ToUpper(testOtherID)+".jsonl") {
		t.Fatal("an upper case id was allowed")
	}
	if allowedRel("pi", testID, piDir+piName(testOtherID)) || allowedRel("pi", testOtherID, piDir+piName(testID)) {
		t.Fatal("a file of another session was allowed")
	}
	// A directory name pi could not have written is refused: a separator or a
	// control character in it.
	for _, dir := range []string{"--a\\b--", "--a\x01b--", "--a\nb--", "----a", "a--"} {
		if allowedRel("pi", testID, ".pi/agent/sessions/"+dir+"/"+piName(testID)) {
			t.Fatalf("directory %q was allowed", dir)
		}
	}
	// An identifier that names a credential file or is not a pi default id never
	// reaches the file system.
	for _, id := range []string{"auth", "../auth", "auth.json", "mcp-auth", "my-custom-id", "ses_0123456789abcdefABCDEFGHIJ", ""} {
		if _, err := OpenSession(home, os.Getuid(), "pi", id); !errors.Is(err, ErrRefused) {
			t.Fatalf("id %q: %v", id, err)
		}
	}
}

func TestTranscriptPiRefusesSymlinkEscapes(t *testing.T) {
	outside := t.TempDir()
	put(t, outside, "stolen.jsonl", piSource(piUser(1, "PLANTED-OUTSIDE")).String())
	// A symlinked session file.
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, piDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "stolen.jsonl"), filepath.Join(home, piDir, piName(testID))); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenSession(home, os.Getuid(), "pi", testID); !errors.Is(err, ErrRefused) {
		t.Fatalf("leaf symlink: %v", err)
	}
	// A symlinked per-directory folder that points outside the home.
	home2 := t.TempDir()
	put(t, outside, "dir/"+piName(testID), piSource(piUser(1, "PLANTED-OUTSIDE")).String())
	if err := os.MkdirAll(filepath.Join(home2, ".pi/agent/sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "dir"), filepath.Join(home2, ".pi/agent/sessions/--linked--")); err != nil {
		t.Fatal(err)
	}
	if f, err := OpenSession(home2, os.Getuid(), "pi", testID); err == nil || !errors.Is(err, ErrRefused) {
		if f != nil {
			f.Close()
		}
		t.Fatalf("folder symlink: %v", err)
	}
	// A symlinked sessions root, and a symlinked agent dir.
	home3 := t.TempDir()
	put(t, outside, "sessions/--work-app--/"+piName(testID), piSource(piUser(1, "PLANTED-OUTSIDE")).String())
	if err := os.MkdirAll(filepath.Join(home3, ".pi/agent"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "sessions"), filepath.Join(home3, ".pi/agent/sessions")); err != nil {
		t.Fatal(err)
	}
	if f, err := OpenSession(home3, os.Getuid(), "pi", testID); err == nil {
		f.Close()
		t.Fatal("symlinked sessions root was followed")
	}
	home4 := t.TempDir()
	put(t, outside, "agent/sessions/--work-app--/"+piName(testID), piSource(piUser(1, "PLANTED-OUTSIDE")).String())
	if err := os.MkdirAll(filepath.Join(home4, ".pi"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "agent"), filepath.Join(home4, ".pi/agent")); err != nil {
		t.Fatal(err)
	}
	if f, err := OpenSession(home4, os.Getuid(), "pi", testID); err == nil {
		f.Close()
		t.Fatal("symlinked agent dir was followed")
	}
}

func TestTranscriptPiRefusesInTreeSymlinks(t *testing.T) {
	home := t.TempDir()
	put(t, home, piDir+piName(testOtherID), piSource(piUser(1, "PLANTED-SIBLING-SESSION")).String())
	put(t, home, ".pi/agent/auth.json", `{"access":"PLANTED-CRED"}`)
	link := filepath.Join(home, piDir, piName(testID))
	for _, target := range []string{piName(testOtherID), "../../../auth.json"} {
		_ = os.Remove(link)
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if f, err := OpenSession(home, os.Getuid(), "pi", testID); !errors.Is(err, ErrRefused) {
			if f != nil {
				f.Close()
			}
			t.Fatalf("symlink to %s: %v", target, err)
		}
	}
}

// A folder that links to a sibling folder lies inside the root, so os.Root
// follows it. It must not make the real session ambiguous or be what is read.
func TestTranscriptPiFolderLinkInsideTheHomeIsRefused(t *testing.T) {
	home := t.TempDir()
	put(t, home, piDir+piName(testID), piSource(piUser(1, "the real one")).String())
	if err := os.Symlink("--work-app--", filepath.Join(home, ".pi/agent/sessions/--alias--")); err != nil {
		t.Fatal(err)
	}
	f, err := OpenSession(home, os.Getuid(), "pi", testID)
	if err != nil {
		t.Fatalf("real session not found beside a folder link: %v", err)
	}
	defer f.Close()
	if got := tailText(t, f, "pi"); strings.Join(got, ",") != "the real one" {
		t.Fatalf("read %v", got)
	}
}

func TestTranscriptPiAmbiguousIdentifierIsRefused(t *testing.T) {
	home := t.TempDir()
	put(t, home, piDir+piName(testID), piSource(piUser(1, "one")).String())
	put(t, home, piOtherDir+"2026-12-02T10-00-00-000Z_"+testID+".jsonl", piSource(piUser(1, "two")).String())
	if _, err := OpenSession(home, os.Getuid(), "pi", testID); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("ambiguous: %v", err)
	}
	// Two files of the same id in one folder are as ambiguous.
	home2 := t.TempDir()
	put(t, home2, piDir+piName(testID), "a\n")
	put(t, home2, piDir+"2026-12-02T10-00-00-000Z_"+testID+".jsonl", "b\n")
	if _, err := OpenSession(home2, os.Getuid(), "pi", testID); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("ambiguous in one folder: %v", err)
	}
}

func TestTranscriptPiRefusesALeafSwappedAfterTheCheck(t *testing.T) {
	home := t.TempDir()
	real := put(t, home, piDir+piName(testID), piSource(piUser(1, "mine")).String())
	put(t, home, piDir+piName(testOtherID), piSource(piUser(1, "PLANTED-SWAP-TARGET")).String())
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	beforeOpen = func() {
		_ = os.Remove(real)
		_ = os.Symlink(piName(testOtherID), real)
	}
	defer func() { beforeOpen = nil }()
	f, err := openAllowed(root, os.Getuid(), "pi", testID, piDir+piName(testID))
	if f != nil {
		f.Close()
	}
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("swap not refused: %v", err)
	}
}

// The lookup reads names in fixed totals. Past them it fails closed: it does
// not read part of a directory and call the rest missing.
func TestTranscriptPiLookupIsBounded(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, piDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxPiDirNames+1; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("junk-%06d", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := OpenSession(home, os.Getuid(), "pi", testID); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("an over-full folder was not refused: %v", err)
	}
}

// TestTranscriptPiLookupTotalIsBounded pins the bound on names read across
// every per-directory folder: past it the lookup fails closed even when no
// single folder is over its own bound, and even when the session is present.
func TestTranscriptPiLookupTotalIsBounded(t *testing.T) {
	if maxPiDirNames != 16384 || maxPiTotalNames != 65536 {
		t.Fatalf("pi lookup bounds changed: %d per folder, %d in total", maxPiDirNames, maxPiTotalNames)
	}
	defer func(d, n int) { maxPiDirNames, maxPiTotalNames = d, n }(maxPiDirNames, maxPiTotalNames)
	maxPiDirNames, maxPiTotalNames = 10, 12
	home := t.TempDir()
	put(t, home, piDir+piName(testID), piSource(piUser(1, "mine")).String())
	for i := 0; i < 5; i++ {
		put(t, home, piDir+fmt.Sprintf("junk-%02d", i), "")
	}
	// Six names in one folder are under both bounds.
	f, err := OpenSession(home, os.Getuid(), "pi", testID)
	if err != nil {
		t.Fatalf("under the bound: %v", err)
	}
	_ = f.Close()
	// Seven more in a second folder: each folder is under its own bound, the
	// total is over.
	for i := 0; i < 7; i++ {
		put(t, home, piOtherDir+fmt.Sprintf("junk-%02d", i), "")
	}
	if _, err := OpenSession(home, os.Getuid(), "pi", testID); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("over the total bound was not refused: %v", err)
	}
}
