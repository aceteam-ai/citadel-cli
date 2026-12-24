package cmd

import (
	"bytes"
	"strings"
	"testing"
)

func TestBrowserUnlockKeyShowNeverCreatesAndRotateIsExplicit(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	if err := runBrowserUnlockKey(&out, dir, "show"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "No browser unlock key yet") || browserUnlockKeyStatusLine(dir) != "" {
		t.Fatalf("show created a key: %q", out.String())
	}
	out.Reset()
	if err := runBrowserUnlockKey(&out, dir, "rotate"); err != nil {
		t.Fatal(err)
	}
	fp := browserUnlockKeyStatusLine(dir)
	if !strings.HasPrefix(fp, "sha256:") || !strings.Contains(out.String(), "version 1: "+fp) {
		t.Fatalf("rotate output %q, status %q", out.String(), fp)
	}
	out.Reset()
	if err := runBrowserUnlockKey(&out, dir, "rotate"); err != nil {
		t.Fatal(err)
	}
	if next := browserUnlockKeyStatusLine(dir); next == fp || !strings.Contains(out.String(), "version 2") {
		t.Fatalf("second rotate did not replace the key: %q", out.String())
	}
	if err := runBrowserUnlockKey(&out, dir, "delete"); err == nil {
		t.Fatal("unknown action accepted")
	}
}
