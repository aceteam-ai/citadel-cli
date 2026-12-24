//go:build linux || darwin

package housekeeping

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// storeFixture builds a store of kind plus extra entries: a trailing slash
// makes a directory, anything else a file.
func storeFixture(t *testing.T, kind string, extra ...string) string {
	t.Helper()
	root := privateDir(t)
	entries := []string{"v10/files/0a/", "v10/files/ff/", "v10/index/", "v10/projects/",
		"v10/https+++codeload.example+pkg+tar.gz+abc/", "v11/files/00/", "v11/links/", "v11/.tmp/", "v11/index.db", "v11/.pnpm-needs-build-marker"}
	if kind == "uv_cache" {
		entries = []string{"archive-v0/", "wheels-v5/", "sdists-v9/", "built-wheels-v3/", ".tmpAb12Cd/", ".lock", ".gitignore"}
		if err := os.WriteFile(filepath.Join(root, "CACHEDIR.TAG"), []byte(cachedirTagSignature), 0600); err != nil {
			t.Fatal(err)
		}
	}
	addEntries(t, root, append(entries, extra...)...)
	return root
}

func addEntries(t *testing.T, root string, entries ...string) {
	t.Helper()
	for _, entry := range entries {
		path := filepath.Join(root, entry)
		dir := path
		if entry[len(entry)-1] != '/' {
			dir = filepath.Dir(path)
		}
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if dir != path {
			if err := os.WriteFile(path, nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestNativePruneNeverReachesToolForARootThatIsNotAStore(t *testing.T) {
	tagOnly := privateDir(t)
	if err := os.WriteFile(filepath.Join(tagOnly, "CACHEDIR.TAG"), []byte(cachedirTagSignature), 0600); err != nil {
		t.Fatal(err)
	}
	addEntries(t, tagOnly, "debug/") // another tool's tagged cache
	untagged := privateDir(t)
	addEntries(t, untagged, "wheels-v5/", ".lock")
	badTag := privateDir(t)
	addEntries(t, badTag, "wheels-v5/", "CACHEDIR.TAG")
	parent := privateDir(t)
	addEntries(t, parent, "precious/file", "loose.txt", "uv/wheels-v5/", "v10/files/00/")
	linked := storeFixture(t, "uv_cache")
	if err := os.Symlink(parent, filepath.Join(linked, "simple-v18")); err != nil {
		t.Fatal(err)
	}
	linkedPnpm := privateDir(t)
	addEntries(t, linkedPnpm, "v10/index/")
	if err := os.Symlink(parent, filepath.Join(linkedPnpm, "v10", "files")); err != nil {
		t.Fatal(err)
	}
	noFiles := privateDir(t)
	addEntries(t, noFiles, "v10/index/")

	for name, tc := range map[string]struct{ kind, root string }{
		"uv empty directory":        {"uv_cache", privateDir(t)},
		"uv parent directory":       {"uv_cache", parent},
		"uv tag of another tool":    {"uv_cache", tagOnly},
		"uv without a tag":          {"uv_cache", untagged},
		"uv tag without signature":  {"uv_cache", badTag},
		"uv foreign directory":      {"uv_cache", storeFixture(t, "uv_cache", "precious/file")},
		"uv foreign file":           {"uv_cache", storeFixture(t, "uv_cache", "loose.txt")},
		"uv file named as a bucket": {"uv_cache", storeFixture(t, "uv_cache", "git-v0")},
		"uv linked bucket":          {"uv_cache", linked},
		"uv root is a pnpm store":   {"uv_cache", storeFixture(t, "pnpm_store")},
		"pnpm empty directory":      {"pnpm_store", privateDir(t)},
		"pnpm parent directory":     {"pnpm_store", parent},
		"pnpm foreign sibling":      {"pnpm_store", storeFixture(t, "pnpm_store", "precious/file")},
		"pnpm foreign store entry":  {"pnpm_store", storeFixture(t, "pnpm_store", "v10/mydata/keep")},
		"pnpm foreign file shard":   {"pnpm_store", storeFixture(t, "pnpm_store", "v10/files/notes/keep")},
		"pnpm loose file in files":  {"pnpm_store", storeFixture(t, "pnpm_store", "v10/files/loose")},
		"pnpm version foreign":      {"pnpm_store", filepath.Join(storeFixture(t, "pnpm_store", "v10/mydata/keep"), "v10")},
		"pnpm without files":        {"pnpm_store", noFiles},
		"pnpm linked files":         {"pnpm_store", linkedPnpm},
		"pnpm root is a uv cache":   {"pnpm_store", storeFixture(t, "uv_cache")},
	} {
		journal, now := journalFixture(t)
		fake := &fakePrune{free: map[string]uint64{tc.root: 1}, handles: No}
		receipt, err := RunNativePrune(context.Background(), journal,
			Policy{Version: 1, Targets: []PolicyTarget{{ID: "a", Kind: tc.kind, Root: tc.root, KeepFreeBytes: 10}}}, fake.env(now))
		if err != nil || len(fake.calls) != 0 || receipt.Targets[0].Outcome != "skipped" || receipt.Targets[0].Reason != "root_not_a_store" {
			t.Errorf("%s: %+v %v calls=%v", name, receipt, err, fake.calls)
		}
		if names, _ := os.ReadDir(journalPath(t, journal)); len(names) != 0 {
			t.Errorf("%s: skip wrote journal entries", name)
		}
	}
}

func TestNativePruneAcceptsRealStoreShapes(t *testing.T) {
	pnpm := storeFixture(t, "pnpm_store")
	for _, tc := range []struct{ kind, root string }{
		{"uv_cache", storeFixture(t, "uv_cache")},
		{"pnpm_store", pnpm},
		{"pnpm_store", filepath.Join(pnpm, "v10")},
		{"pnpm_store", filepath.Join(pnpm, "v11")},
	} {
		if err := checkNativePruneRoot(tc.kind, tc.root); err != nil {
			t.Errorf("%s refused: %v", tc.kind, err)
		}
	}
}
