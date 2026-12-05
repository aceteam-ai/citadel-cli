//go:build linux

package laneop

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProcessTreeIdentity(t *testing.T) {
	raw := []byte("42 (shell (worker)) S 10 " + strings.Repeat("0 ", 17) + "123\n")
	identity, ok := parseProcIdentity(raw)
	if !ok || identity.parent != 10 || identity.start != "123" {
		t.Fatalf("parsed identity: %+v, %v", identity, ok)
	}
	if _, ok := parseProcIdentity([]byte("malformed")); ok {
		t.Fatal("malformed process stat accepted")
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

func TestHarnessProcessRequiresPinnedInstalledInode(t *testing.T) {
	root := t.TempDir()
	trusted := filepath.Join(root, "trusted-codex")
	lookalike := filepath.Join(root, "codex-dev")
	for _, path := range []string{trusted, lookalike} {
		if err := os.WriteFile(path, []byte("binary"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Stat(trusted)
	if err != nil {
		t.Fatal(err)
	}
	procRoot := filepath.Join(root, "proc")
	proc := filepath.Join(procRoot, "42")
	if err := os.MkdirAll(proc, 0700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(proc, "exe")
	if err := os.Symlink(lookalike, exe); err != nil {
		t.Fatal(err)
	}
	target := installedHarness{path: trusted, info: info}
	uid, ok := procOwner(procRoot, 42)
	if !ok || harnessProcessAt(procRoot, 42, target, uid) {
		t.Fatal("look-alike executable accepted")
	}
	if err := os.Remove(exe); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(trusted, exe); err != nil {
		t.Fatal(err)
	}
	if !harnessProcessAt(procRoot, 42, target, uid) {
		t.Fatal("pinned executable refused")
	}
	if err := os.Rename(trusted, trusted+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(trusted, []byte("replacement"), 0700); err != nil {
		t.Fatal(err)
	}
	if harnessProcessAt(procRoot, 42, target, uid) {
		t.Fatal("replaced installation accepted")
	}
}

func TestHarnessNodeEntrypointAndReadBounds(t *testing.T) {
	root := t.TempDir()
	node := filepath.Join(root, "node")
	script := filepath.Join(root, "claude.js")
	lookalike := filepath.Join(root, "other", "claude.js")
	if err := os.Mkdir(filepath.Dir(lookalike), 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{node, script, lookalike} {
		if err := os.WriteFile(path, []byte("content"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	nodeInfo, _ := os.Stat(node)
	scriptInfo, _ := os.Stat(script)
	target := installedHarness{path: script, info: scriptInfo, interpreter: node, interpreterInfo: nodeInfo}
	procRoot := filepath.Join(root, "proc")
	proc := filepath.Join(procRoot, "51")
	if err := os.MkdirAll(proc, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(node, filepath.Join(proc, "exe")); err != nil {
		t.Fatal(err)
	}
	uid, ok := procOwner(procRoot, 51)
	if !ok {
		t.Fatal("missing process owner")
	}
	cmdline := filepath.Join(proc, "cmdline")
	if err := os.WriteFile(cmdline, []byte("node\x00"+lookalike+"\x00"), 0600); err != nil {
		t.Fatal(err)
	}
	if harnessProcessAt(procRoot, 51, target, uid) {
		t.Fatal("look-alike script accepted")
	}
	if err := os.WriteFile(cmdline, []byte("node\x00"+script+"\x00"), 0600); err != nil {
		t.Fatal(err)
	}
	if !harnessProcessAt(procRoot, 51, target, uid) {
		t.Fatal("pinned script refused")
	}
	if err := os.WriteFile(cmdline, []byte("node\x00"+script+"\x00"+strings.Repeat("x", maxProcCmdlineBytes)), 0600); err != nil {
		t.Fatal(err)
	}
	if harnessProcessAt(procRoot, 51, target, uid) {
		t.Fatal("oversized cmdline accepted")
	}
	if _, ok := readBoundedFile(cmdline, maxProcCmdlineBytes); ok {
		t.Fatal("oversized proc read accepted")
	}
}

func TestScanProcNamesBoundsAndCancellation(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"1", "2", "3"} {
		if err := os.Mkdir(filepath.Join(root, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	visited := 0
	if scanProcNames(context.Background(), root, 2, func(int) { visited++ }) || visited > 2 {
		t.Fatal("process directory overflow accepted")
	}
	if !scanProcNames(context.Background(), root, 3, func(int) {}) {
		t.Fatal("bounded process directory refused")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if scanProcNames(ctx, root, 3, func(int) {}) {
		t.Fatal("cancelled scan accepted")
	}
}
