//go:build linux || darwin

package sessiontranscript

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const qwenChats = ".qwen/projects/-work-app/chats/"

func TestTranscriptQwenOpensOnlyTheNamedSession(t *testing.T) {
	home := t.TempDir()
	put(t, home, qwenChats+testID+".jsonl", qwenUser(1, "mine"))
	// Another session in the same directory, and the files that sit beside a
	// chat, must never be opened: they are unreadable, so any open fails.
	for _, rel := range []string{
		qwenChats + testOtherID + ".jsonl",
		qwenChats + testID + ".runtime.json",
		".qwen/oauth_creds.json",
		".qwen/settings.json",
	} {
		if err := os.Chmod(put(t, home, rel, `{"access_token":"PLANTED-CRED"}`), 0); err != nil {
			t.Fatal(err)
		}
	}
	f, err := OpenSession(home, os.Getuid(), "qwen", testID)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if got := tailText(t, f, "qwen"); strings.Join(got, ",") != "mine" {
		t.Fatalf("read %v", got)
	}
	if _, err := OpenSession(home, os.Getuid(), "qwen", "11111111-2222-4333-8444-000000000000"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing session: %v", err)
	}
	// A Claude path is not a Qwen session, and a Qwen path is not a Claude one.
	if _, err := OpenSession(home, os.Getuid(), "claude", testID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("claude lookup reached the qwen home: %v", err)
	}
}

func TestTranscriptQwenRefusesCredentialAndNonSessionFiles(t *testing.T) {
	home := t.TempDir()
	put(t, home, qwenChats+testID+".jsonl", qwenUser(1, "ok"))
	for _, rel := range []string{
		".qwen/oauth_creds.json", ".qwen/settings.json", ".qwen/mcp-oauth-tokens.json", ".qwen/installation_id",
		".qwen/projects/-work-app/chats/oauth_creds.json",
		".qwen/projects/-work-app/chats/" + testID + ".runtime.json",
		".qwen/projects/-work-app/chats/" + testID + ".title.json",
		".qwen/projects/-work-app/" + testID + ".jsonl",
		".qwen/projects/-work-app/chats/nested/" + testID + ".jsonl",
		".qwen/projects/-work-app/other/" + testID + ".jsonl",
		".qwen/tmp/-work-app/chats/" + testID + ".jsonl",
	} {
		put(t, home, rel, `{"access_token":"PLANTED-CRED"}`)
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, rel := range []string{
		".qwen/oauth_creds.json",
		".qwen/settings.json",
		".qwen/mcp-oauth-tokens.json",
		".qwen/installation_id",
		".qwen/projects/-work-app/chats/oauth_creds.json",
		".qwen/projects/-work-app/chats/" + testID + ".runtime.json",
		".qwen/projects/-work-app/chats/" + testID + ".title.json",
		".qwen/projects/-work-app/chats/" + testID + ".jsonl.bak",
		".qwen/projects/-work-app/chats/" + testOtherID + ".jsonl",
		".qwen/projects/-work-app/" + testID + ".jsonl",
		".qwen/projects/-work-app/chats/nested/" + testID + ".jsonl",
		".qwen/projects/-work-app/other/" + testID + ".jsonl",
		".qwen/projects/-work-app/chats/" + testID + ".jsonl/extra",
		".qwen/projects/../oauth_creds.json",
		".qwen/projects/-work-app/chats/../../../oauth_creds.json",
		".qwen/projects/../projects/-work-app/chats/" + testID + ".jsonl",
		".qwen/projects/../tmp/-work-app/chats/" + testID + ".jsonl",
		".qwen/tmp/-work-app/chats/" + testID + ".jsonl",
		".claude/projects/-work-app/chats/" + testID + ".jsonl",
	} {
		if f, err := openAllowed(root, os.Getuid(), "qwen", testID, rel); !errors.Is(err, ErrRefused) {
			if f != nil {
				f.Close()
			}
			t.Fatalf("%s not refused: %v", rel, err)
		}
	}
	// allowedRel accepts exactly the one shape.
	if !allowedRel("qwen", testID, qwenChats+testID+".jsonl") {
		t.Fatal("the session file was refused")
	}
	// An identifier that names a credential file never reaches the file system.
	for _, id := range []string{"oauth_creds", "../oauth_creds", "settings.json", "mcp-oauth-tokens", ""} {
		if _, err := OpenSession(home, os.Getuid(), "qwen", id); !errors.Is(err, ErrRefused) {
			t.Fatalf("id %q: %v", id, err)
		}
	}
}

func TestTranscriptQwenRefusesSymlinkEscapes(t *testing.T) {
	outside := t.TempDir()
	put(t, outside, "stolen.jsonl", qwenUser(1, "PLANTED-OUTSIDE"))
	// A symlinked chat file.
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".qwen/projects/leaf/chats"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "stolen.jsonl"), filepath.Join(home, ".qwen/projects/leaf/chats", testID+".jsonl")); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenSession(home, os.Getuid(), "qwen", testID); !errors.Is(err, ErrRefused) {
		t.Fatalf("leaf symlink: %v", err)
	}
	// A symlinked chats directory that points outside the home.
	home2 := t.TempDir()
	put(t, outside, "chats/"+testID+".jsonl", qwenUser(1, "PLANTED-OUTSIDE"))
	if err := os.MkdirAll(filepath.Join(home2, ".qwen/projects/slug"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "chats"), filepath.Join(home2, ".qwen/projects/slug/chats")); err != nil {
		t.Fatal(err)
	}
	if f, err := OpenSession(home2, os.Getuid(), "qwen", testID); err == nil || !errors.Is(err, ErrRefused) {
		if f != nil {
			f.Close()
		}
		t.Fatalf("chats symlink outside: %v", err)
	}
	// A symlinked project directory.
	home3 := t.TempDir()
	put(t, outside, "dir/chats/"+testID+".jsonl", qwenUser(1, "PLANTED-OUTSIDE"))
	if err := os.MkdirAll(filepath.Join(home3, ".qwen/projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "dir"), filepath.Join(home3, ".qwen/projects/linked")); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenSession(home3, os.Getuid(), "qwen", testID); !errors.Is(err, ErrRefused) {
		t.Fatalf("project symlink: %v", err)
	}
	// A symlinked harness root.
	home4 := t.TempDir()
	put(t, outside, "projects/slug/chats/"+testID+".jsonl", qwenUser(1, "PLANTED-OUTSIDE"))
	if err := os.MkdirAll(filepath.Join(home4, ".qwen"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "projects"), filepath.Join(home4, ".qwen/projects")); err != nil {
		t.Fatal(err)
	}
	if f, err := OpenSession(home4, os.Getuid(), "qwen", testID); err == nil {
		f.Close()
		t.Fatal("symlinked projects root was followed")
	}
}

func TestTranscriptQwenRefusesInTreeSymlinks(t *testing.T) {
	home := t.TempDir()
	put(t, home, ".qwen/projects/slug/chats/"+testOtherID+".jsonl", qwenUser(1, "PLANTED-SIBLING-SESSION"))
	put(t, home, ".qwen/oauth_creds.json", `{"access_token":"PLANTED-CRED"}`)
	link := filepath.Join(home, ".qwen/projects/slug/chats", testID+".jsonl")
	// A relative link to a sibling session, and to a credential file.
	for _, target := range []string{testOtherID + ".jsonl", "../../../oauth_creds.json"} {
		_ = os.Remove(link)
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if f, err := OpenSession(home, os.Getuid(), "qwen", testID); !errors.Is(err, ErrRefused) {
			if f != nil {
				f.Close()
			}
			t.Fatalf("symlink to %s: %v", target, err)
		}
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if f, err := openAllowed(root, os.Getuid(), "qwen", testID, ".qwen/projects/slug/chats/"+testID+".jsonl"); !errors.Is(err, ErrRefused) {
		if f != nil {
			f.Close()
		}
		t.Fatalf("openAllowed followed a symlink: %v", err)
	}
}

// A chats directory that links to a sibling project's chats lies inside the
// root, so os.Root follows it. It must be refused, and must not make the real
// session ambiguous or be the file that is read.
func TestTranscriptQwenChatsLinkInsideTheHomeIsRefused(t *testing.T) {
	home := t.TempDir()
	put(t, home, ".qwen/projects/real/chats/"+testID+".jsonl", qwenUser(1, "the real one"))
	if err := os.MkdirAll(filepath.Join(home, ".qwen/projects/alias"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../real/chats", filepath.Join(home, ".qwen/projects/alias/chats")); err != nil {
		t.Fatal(err)
	}
	f, err := OpenSession(home, os.Getuid(), "qwen", testID)
	if err != nil {
		t.Fatalf("real session not found beside a chats link: %v", err)
	}
	defer f.Close()
	if got := tailText(t, f, "qwen"); strings.Join(got, ",") != "the real one" {
		t.Fatalf("read %v", got)
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	// A direct open through the link is refused by the pinned-parent opener.
	if h, err := openAllowed(root, os.Getuid(), "qwen", testID, ".qwen/projects/alias/chats/"+testID+".jsonl"); !errors.Is(err, ErrRefused) {
		if h != nil {
			h.Close()
		}
		t.Fatalf("open through the chats link: %v", err)
	}
}

func TestTranscriptQwenAmbiguousIdentifierIsRefused(t *testing.T) {
	home := t.TempDir()
	put(t, home, ".qwen/projects/a/chats/"+testID+".jsonl", qwenUser(1, "one"))
	put(t, home, ".qwen/projects/b/chats/"+testID+".jsonl", qwenUser(1, "two"))
	if _, err := OpenSession(home, os.Getuid(), "qwen", testID); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("ambiguous: %v", err)
	}
}

func TestTranscriptQwenRefusesALeafSwappedAfterTheCheck(t *testing.T) {
	home := t.TempDir()
	real := put(t, home, qwenChats+testID+".jsonl", qwenUser(1, "mine"))
	put(t, home, qwenChats+testOtherID+".jsonl", qwenUser(1, "PLANTED-SWAP-TARGET"))
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	beforeOpen = func() {
		_ = os.Remove(real)
		_ = os.Symlink(testOtherID+".jsonl", real)
	}
	defer func() { beforeOpen = nil }()
	f, err := openAllowed(root, os.Getuid(), "qwen", testID, qwenChats+testID+".jsonl")
	if f != nil {
		f.Close()
	}
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("swap not refused: %v", err)
	}
}
