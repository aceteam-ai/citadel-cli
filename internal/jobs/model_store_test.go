package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/services"
	"gopkg.in/yaml.v3"
)

// useModelStore points the model-store provider at cfg for one test, redirects
// the default llamacpp directory into a temp dir, hides every HuggingFace
// downloader (a no-op or a refusal must never reach one) and stubs the repo
// tree. Nothing here touches the real home directory or node config.
func useModelStore(t *testing.T, cfg services.ModelStoreConfig, tree []hfTreeEntry, treeErr error) (defaultDir string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PATH", t.TempDir())
	origProv, origDir, origTree := modelStoreConfigProvider, llamaCppCacheDirFn, hfRepoTreeFn
	t.Cleanup(func() {
		modelStoreConfigProvider, llamaCppCacheDirFn, hfRepoTreeFn = origProv, origDir, origTree
	})
	defaultDir = filepath.Join(t.TempDir(), "default-llamacpp")
	llamaCppCacheDirFn = func() string { return defaultDir }
	SetModelStoreConfigProvider(func() services.ModelStoreConfig { return cfg })
	hfRepoTreeFn = func(context.Context, string) ([]hfTreeEntry, error) { return tree, treeErr }
	return defaultDir
}

func newJobStore(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "store")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func storeCfg(engine, root string) services.ModelStoreConfig {
	return services.ModelStoreConfig{Roots: map[string]string{engine: root}}
}

func writeStoreFile(t *testing.T, root, rel string, data []byte) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func listTree(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil {
			out = append(out, p)
		}
		return nil
	})
	return out
}

func pullJob(engine, model string, extra map[string]string) *nexus.Job {
	payload := map[string]string{"engine": engine, "model_name": model}
	for k, v := range extra {
		payload[k] = v
	}
	return makeJob(payload)
}

func TestPullCustomFlatStoreIsANoOpWhenEverythingIsPresent(t *testing.T) {
	root := newJobStore(t)
	writeStoreFile(t, root, "m-Q4.gguf", []byte("12345"))
	writeStoreFile(t, root, "sub/tok.json", []byte("{}"))
	tree := []hfTreeEntry{
		{Type: "file", Path: "m-Q4.gguf", Size: 5},
		{Type: "file", Path: "sub/tok.json", Size: 2},
		{Type: "directory", Path: "sub"},
	}
	def := useModelStore(t, storeCfg("llamacpp", root), tree, nil)
	before := listTree(t, root)

	out, err := (&ModelCachePullHandler{}).Execute(JobContext{}, makeJob(map[string]string{"engine": "llamacpp", "model_name": "org/repo"}))
	if err != nil {
		t.Fatalf("a fully present store must be a no-op success, got %v", err)
	}
	if s := string(out); !strings.Contains(s, `"status":"cached"`) || !strings.Contains(s, "nothing downloaded") || !strings.Contains(s, `"size_bytes":7`) {
		t.Errorf("result = %s", s)
	}
	if after := listTree(t, root); strings.Join(after, "|") != strings.Join(before, "|") {
		t.Errorf("the pull changed the store: %v -> %v", before, after)
	}
	if _, err := os.Stat(def); err == nil {
		t.Error("the default directory must not be created when a store is configured")
	}
}

func TestPullCustomStoreHonorsPatterns(t *testing.T) {
	root := newJobStore(t)
	writeStoreFile(t, root, "m-Q4.gguf", []byte("12345"))
	tree := []hfTreeEntry{
		{Type: "file", Path: "m-Q4.gguf", Size: 5},
		{Type: "file", Path: "m-Q8.gguf", Size: 9}, // not requested, not present
	}
	useModelStore(t, storeCfg("llamacpp", root), tree, nil)
	if _, err := (&ModelCachePullHandler{}).Execute(JobContext{}, makeJob(map[string]string{
		"engine": "llamacpp", "model_name": "org/repo", "allow_patterns": `["*Q4.gguf"]`,
	})); err != nil {
		t.Fatalf("only the requested quant must be checked: %v", err)
	}
}

func TestPullCustomHubStoreIsANoOpWithoutCopying(t *testing.T) {
	root := newJobStore(t)
	const commit = "0123456789abcdef0123456789abcdef01234567"
	data := []byte("hub-weights")
	sum := sha256.Sum256(data)
	repoDir := filepath.Join(root, "models--org--repo")
	writeStoreFile(t, repoDir, "blobs/"+hex.EncodeToString(sum[:]), data)
	snap := filepath.Join(repoDir, "snapshots", commit)
	if err := os.MkdirAll(snap, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../blobs/"+hex.EncodeToString(sum[:]), filepath.Join(snap, "m.gguf")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	writeStoreFile(t, repoDir, "refs/main", []byte(commit))
	tree := []hfTreeEntry{{Type: "file", Path: "m.gguf", Size: int64(len(data))}}
	useModelStore(t, storeCfg("llamacpp", root), tree, nil)
	before := listTree(t, root)

	for _, extra := range []map[string]string{
		nil,
		{"revision": commit},
		{"revision": "main"},
		{"sha256": `{"m.gguf":"` + hex.EncodeToString(sum[:]) + `"}`},
	} {
		out, err := (&ModelCachePullHandler{}).Execute(JobContext{}, pullJob("llamacpp", "org/repo", extra))
		if err != nil {
			t.Fatalf("extra %v: %v", extra, err)
		}
		if !strings.Contains(string(out), "nothing downloaded") {
			t.Errorf("extra %v: result = %s", extra, out)
		}
	}
	if after := listTree(t, root); strings.Join(after, "|") != strings.Join(before, "|") {
		t.Errorf("the pull copied or wrote into the hub store")
	}
}

func TestPullCustomStoreRefusesToWriteWhenReadOnly(t *testing.T) {
	root := newJobStore(t)
	writeStoreFile(t, root, "have.gguf", []byte("abc"))
	if err := os.Chmod(root, 0o555); err != nil { // owned but not writable: read-only
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o755) })
	tree := []hfTreeEntry{
		{Type: "file", Path: "have.gguf", Size: 3},
		{Type: "file", Path: "missing.gguf", Size: 10},
	}
	useModelStore(t, storeCfg("llamacpp", root), tree, nil)
	before := listTree(t, root)

	_, err := (&ModelCachePullHandler{}).Execute(JobContext{}, makeJob(map[string]string{"engine": "llamacpp", "model_name": "org/repo"}))
	if !errors.Is(err, ErrModelStoreReadOnly) || !strings.Contains(err.Error(), "missing.gguf") {
		t.Fatalf("err = %v, want a read-only refusal naming the missing file", err)
	}
	if strings.Contains(err.Error(), "no HuggingFace CLI") {
		t.Fatal("a read-only store must be refused before a downloader is considered")
	}
	if after := listTree(t, root); strings.Join(after, "|") != strings.Join(before, "|") {
		t.Error("a read-only store was written")
	}

	// A wrong size on a present file is also "not verified", so also refused.
	tree[0].Size = 99
	if _, err := (&ModelCachePullHandler{}).Execute(JobContext{}, makeJob(map[string]string{"engine": "llamacpp", "model_name": "org/repo"})); !errors.Is(err, ErrModelStoreReadOnly) {
		t.Fatalf("size mismatch err = %v", err)
	}
}

func TestPullCustomStoreVerifiesPinnedSHA256(t *testing.T) {
	root := newJobStore(t)
	data := []byte("pinned-bytes")
	writeStoreFile(t, root, "m.gguf", data)
	sum := sha256.Sum256(data)
	good := hex.EncodeToString(sum[:])
	if err := os.Chmod(root, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o755) })
	tree := []hfTreeEntry{{Type: "file", Path: "m.gguf", Size: int64(len(data))}}
	useModelStore(t, storeCfg("llamacpp", root), tree, nil)
	h := &ModelCachePullHandler{}

	if _, err := h.Execute(JobContext{}, pullJob("llamacpp", "org/repo", map[string]string{"sha256": `{"m.gguf":"` + good + `"}`})); err != nil {
		t.Fatalf("matching pin: %v", err)
	}
	_, err := h.Execute(JobContext{}, pullJob("llamacpp", "org/repo", map[string]string{"sha256": `{"m.gguf":"` + strings.Repeat("0", 64) + `"}`}))
	if !errors.Is(err, ErrModelStoreReadOnly) || !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("wrong pin err = %v, want a refusal naming the mismatch", err)
	}
	if _, err := h.Execute(JobContext{}, pullJob("llamacpp", "org/repo", map[string]string{"sha256": `{"other.gguf":"` + good + `"}`})); err == nil || !strings.Contains(err.Error(), "not among the requested files") {
		t.Fatalf("pin for an unrequested file err = %v", err)
	}
	for _, bad := range []map[string]string{
		{"sha256": `not json`},
		{"sha256": `{"../x":"` + good + `"}`},
		{"sha256": `{"m.gguf":"zz"}`},
		{"revision": "--evil"},
		{"revision": "a/b"},
	} {
		if _, err := h.Execute(JobContext{}, pullJob("llamacpp", "org/repo", bad)); err == nil {
			t.Errorf("payload %v must be refused", bad)
		}
	}
}

func TestPullCustomStoreRefusedStoreFailsThePull(t *testing.T) {
	useModelStore(t, storeCfg("llamacpp", "relative/store"), nil, nil)
	_, err := (&ModelCachePullHandler{}).Execute(JobContext{}, makeJob(map[string]string{"engine": "llamacpp", "model_name": "org/repo"}))
	if !errors.Is(err, services.ErrModelStoreRefused) {
		t.Fatalf("err = %v, want the store refusal", err)
	}
}

func TestPullCustomOwnedFlatStoreDownloadsOnlyWhatIsMissing(t *testing.T) {
	root := newJobStore(t)
	tree := []hfTreeEntry{{Type: "file", Path: "m.gguf", Size: 10}}
	useModelStore(t, storeCfg("llamacpp", root), tree, nil)
	// PATH and HOME are empty, so reaching the downloader is the observable
	// proof that an owned flat store with a gap proceeds to a download.
	_, err := (&ModelCachePullHandler{}).Execute(JobContext{}, makeJob(map[string]string{"engine": "llamacpp", "model_name": "org/repo"}))
	if err == nil || !strings.Contains(err.Error(), "no HuggingFace CLI") {
		t.Fatalf("err = %v, want the flow to reach the downloader", err)
	}
}

func TestPullCustomOwnedHubStoreDoesNotDownload(t *testing.T) {
	root := newJobStore(t)
	if err := os.MkdirAll(filepath.Join(root, "models--org--other"), 0o755); err != nil {
		t.Fatal(err)
	}
	tree := []hfTreeEntry{{Type: "file", Path: "m.gguf", Size: 10}}
	useModelStore(t, storeCfg("llamacpp", root), tree, nil)
	_, err := (&ModelCachePullHandler{}).Execute(JobContext{}, makeJob(map[string]string{"engine": "llamacpp", "model_name": "org/repo"}))
	if err == nil || !strings.Contains(err.Error(), "hub layout") || strings.Contains(err.Error(), "no HuggingFace CLI") {
		t.Fatalf("err = %v, want a hub-layout refusal", err)
	}
}

func TestPullCustomStoreWithUnreachableRepoMetadata(t *testing.T) {
	root := newJobStore(t)
	if err := os.Chmod(root, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o755) })
	useModelStore(t, storeCfg("llamacpp", root), nil, errors.New("offline"))
	_, err := (&ModelCachePullHandler{}).Execute(JobContext{}, makeJob(map[string]string{"engine": "llamacpp", "model_name": "org/repo"}))
	if !errors.Is(err, ErrModelStoreReadOnly) {
		t.Fatalf("err = %v, want a read-only refusal (nothing can be verified)", err)
	}
}

func TestPullBonsaiCustomStoreNoOpAndReadOnly(t *testing.T) {
	root := newJobStore(t)
	writeStoreFile(t, root, bonsaiGGUFFile, []byte("bonsai"))
	tree := []hfTreeEntry{{Type: "file", Path: bonsaiGGUFFile, Size: 6}}
	useModelStore(t, services.ModelStoreConfig{Roots: map[string]string{"bonsai": root}}, tree, nil)
	h := &ModelCachePullHandler{}
	job := func() *nexus.Job {
		return makeJob(map[string]string{"engine": "bonsai", "model_name": "x"})
	}
	out, err := h.Execute(JobContext{}, job())
	if err != nil || !strings.Contains(string(out), "nothing downloaded") {
		t.Fatalf("out = %s, err = %v", out, err)
	}

	// A truncated or zero-byte file is not verified, even though it exists.
	if err := os.WriteFile(filepath.Join(root, bonsaiGGUFFile), []byte("bon"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o755) })
	if _, err := h.Execute(JobContext{}, job()); !errors.Is(err, ErrModelStoreReadOnly) {
		t.Fatalf("truncated file err = %v, want a read-only refusal", err)
	}

	// With no repo metadata and no pin there is nothing to verify against.
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, bonsaiGGUFFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o555); err != nil {
		t.Fatal(err)
	}
	hfRepoTreeFn = func(context.Context, string) ([]hfTreeEntry, error) { return nil, errors.New("offline") }
	if _, err := h.Execute(JobContext{}, job()); !errors.Is(err, ErrModelStoreReadOnly) {
		t.Fatalf("zero-byte file with no metadata err = %v, want a refusal", err)
	}
	// A sha256 pin verifies without a tree size.
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	data := []byte("bonsai")
	if err := os.WriteFile(filepath.Join(root, bonsaiGGUFFile), data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o555); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	pinned := makeJob(map[string]string{"engine": "bonsai", "model_name": "x", "sha256": `{"` + bonsaiGGUFFile + `":"` + hex.EncodeToString(sum[:]) + `"}`})
	if out, err := h.Execute(JobContext{}, pinned); err != nil || !strings.Contains(string(out), "nothing downloaded") {
		t.Fatalf("pinned out = %s, err = %v", out, err)
	}
}

// writeFakeHF installs an `hf` stand-in on PATH that records its arguments and
// writes one file into its --local-dir. It downloads nothing.
func writeFakeHF(t *testing.T) (argsFile string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	bin := t.TempDir()
	argsFile = filepath.Join(t.TempDir(), "args")
	script := "#!/bin/sh\necho \"$@\" >> " + argsFile + "\nwhile [ $# -gt 0 ]; do\n  if [ \"$1\" = --local-dir ]; then printf 0123456789 > \"$2/m.gguf\"; fi\n  shift\ndone\n"
	if err := os.WriteFile(filepath.Join(bin, "hf"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	return argsFile
}

func TestPullDownloadsIntoTheApprovedStoreRootOnly(t *testing.T) {
	root := newJobStore(t)
	tree := []hfTreeEntry{{Type: "file", Path: "m.gguf", Size: 10}}
	def := useModelStore(t, storeCfg("llamacpp", root), tree, nil)
	argsFile := writeFakeHF(t)
	want, _ := filepath.EvalSymlinks(root)

	out, err := (&ModelCachePullHandler{}).Execute(JobContext{}, makeJob(map[string]string{"engine": "llamacpp", "model_name": "org/repo"}))
	if err != nil {
		t.Fatalf("pull: %v (%s)", err, out)
	}
	args, _ := os.ReadFile(argsFile)
	if !strings.Contains(string(args), "--local-dir "+want) || strings.Contains(string(args), def) {
		t.Fatalf("downloader args = %q, want --local-dir %s and nothing for the default dir", args, want)
	}
	if _, err := os.Stat(filepath.Join(root, "m.gguf")); err != nil {
		t.Fatalf("the file must land in the store: %v", err)
	}
	if _, err := os.Stat(def); err == nil {
		t.Fatal("the default directory must stay untouched")
	}
}

func TestPullNeverInvokesTheDownloaderForARefusedOrReadOnlyStore(t *testing.T) {
	tree := []hfTreeEntry{{Type: "file", Path: "m.gguf", Size: 10}}
	root := newJobStore(t)
	if err := os.Chmod(root, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o755) })
	for name, cfg := range map[string]services.ModelStoreConfig{
		"read-only": storeCfg("llamacpp", root),
		"refused":   storeCfg("llamacpp", "relative/store"),
	} {
		t.Run(name, func(t *testing.T) {
			def := useModelStore(t, cfg, tree, nil)
			argsFile := writeFakeHF(t)
			if _, err := (&ModelCachePullHandler{}).Execute(JobContext{}, makeJob(map[string]string{"engine": "llamacpp", "model_name": "org/repo"})); err == nil {
				t.Fatal("must be refused")
			}
			if _, err := os.Stat(argsFile); err == nil {
				t.Fatal("the downloader ran")
			}
			if _, err := os.Stat(def); err == nil {
				t.Fatal("a refusal must not fall back to the default directory")
			}
		})
	}
}

func TestPinnedRevisionIgnoresTreeSizesAndFlatFiles(t *testing.T) {
	root := newJobStore(t)
	const commit = "0123456789abcdef0123456789abcdef01234567"
	data := []byte("pinned-snapshot")
	sum := sha256.Sum256(data)
	repoDir := filepath.Join(root, "models--org--repo")
	writeStoreFile(t, repoDir, "blobs/"+hex.EncodeToString(sum[:]), data)
	snap := filepath.Join(repoDir, "snapshots", commit)
	if err := os.MkdirAll(snap, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../blobs/"+hex.EncodeToString(sum[:]), filepath.Join(snap, "m.gguf")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	// The tree describes main, whose file has a different size.
	tree := []hfTreeEntry{{Type: "file", Path: "m.gguf", Size: 999}}
	useModelStore(t, storeCfg("llamacpp", root), tree, nil)
	h := &ModelCachePullHandler{}
	if _, err := h.Execute(JobContext{}, pullJob("llamacpp", "org/repo", map[string]string{"revision": commit})); err != nil {
		t.Fatalf("a correct pinned snapshot must not fail on the main-branch size: %v", err)
	}
	// Without the pin the same request compares against the tree size.
	if _, err := h.Execute(JobContext{}, pullJob("llamacpp", "org/repo", nil)); err == nil {
		t.Fatal("an unpinned request must verify the size")
	}
	// A top-level impostor does not satisfy a pinned revision with no snapshot.
	other := newJobStore(t)
	writeStoreFile(t, other, "m.gguf", make([]byte, 999))
	if err := os.Chmod(other, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(other, 0o755) })
	SetModelStoreConfigProvider(func() services.ModelStoreConfig { return storeCfg("llamacpp", other) })
	if _, err := h.Execute(JobContext{}, pullJob("llamacpp", "org/repo", map[string]string{"revision": commit})); !errors.Is(err, ErrModelStoreReadOnly) {
		t.Fatalf("flat impostor err = %v, want a refusal", err)
	}
}

func TestGGUFSelectionFollowsTheConfiguredStore(t *testing.T) {
	// A refused store errors instead of scanning the default directory.
	def := useModelStore(t, storeCfg("llamacpp", "relative/store"), nil, nil)
	if err := os.MkdirAll(def, 0o755); err != nil {
		t.Fatal(err)
	}
	writeStoreFile(t, def, "d.gguf", []byte("default"))
	if _, err := resolveServiceModelFile("llamacpp", "d.gguf"); !errors.Is(err, services.ErrModelStoreRefused) {
		t.Fatalf("err = %v, want the store refusal, not the default directory's file", err)
	}

	// A configured hub-layout store resolves a repo id and a quantization.
	root := newJobStore(t)
	const commit = "0123456789abcdef0123456789abcdef01234567"
	for _, f := range []string{"m-Q4_K_M.gguf", "m-Q8_0.gguf"} {
		writeHubFixture(t, root, "org/repo", commit, f, []byte(f))
	}
	writeStoreFile(t, filepath.Join(root, "models--org--repo"), "refs/main", []byte(commit))
	SetModelStoreConfigProvider(func() services.ModelStoreConfig { return storeCfg("llamacpp", root) })
	base := "models--org--repo/snapshots/" + commit + "/"
	got, err := resolveServiceModelFile("llamacpp", "org/repo:Q4_K_M")
	if err != nil || got != base+"m-Q4_K_M.gguf" {
		t.Fatalf("hub repo:quant = %q, %v", got, err)
	}
	if _, err := resolveServiceModelFile("llamacpp", "org/repo"); !errors.Is(err, services.ErrGGUFAmbiguous) {
		t.Fatalf("two quants in one snapshot err = %v, want ambiguity", err)
	}
	if got, err = resolveServiceModelFile("llamacpp", base+"m-Q8_0.gguf"); err != nil || got != base+"m-Q8_0.gguf" {
		t.Fatalf("hub exact path = %q, %v", got, err)
	}
}

// writeHubFixture lays a hub snapshot file down as a relative symlink into blobs/.
func writeHubFixture(t *testing.T, root, repo, commit, file string, data []byte) {
	t.Helper()
	repoDir := filepath.Join(root, "models--"+strings.ReplaceAll(repo, "/", "--"))
	sum := sha256.Sum256(data)
	blob := hex.EncodeToString(sum[:])
	writeStoreFile(t, repoDir, "blobs/"+blob, data)
	snap := filepath.Join(repoDir, "snapshots", commit)
	if err := os.MkdirAll(snap, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../blobs/"+blob, filepath.Join(snap, file)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

func TestEvictRefusesAConfiguredModelStore(t *testing.T) {
	root := newJobStore(t)
	writeStoreFile(t, root, "m.gguf", []byte("keep me"))
	useModelStore(t, storeCfg("llamacpp", root), nil, nil)
	_, err := (&ModelCacheEvictHandler{}).Execute(JobContext{}, makeJob(map[string]string{"engine": "llamacpp", "model_name": "m.gguf"}))
	if err == nil || !strings.Contains(err.Error(), "operator-managed") {
		t.Fatalf("err = %v, want a refusal", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, "m.gguf")); statErr != nil {
		t.Fatalf("eviction deleted from the operator's store: %v", statErr)
	}
}

// TestEvictDeletesFromTheGatedStoreRootOnly is the delete-path twin of
// TestPullDownloadsIntoTheApprovedStoreRootOnly (#2238): the eviction must
// delete from the root the store gate approved, never a directory it
// re-resolves afterwards (a manifest change between the two resolutions must
// not redirect the delete).
func TestEvictDeletesFromTheGatedStoreRootOnly(t *testing.T) {
	def := useModelStore(t, services.ModelStoreConfig{}, nil, nil)
	if err := os.MkdirAll(def, 0o755); err != nil {
		t.Fatal(err)
	}
	writeStoreFile(t, def, "m.gguf", []byte("default"))
	other := newJobStore(t)
	writeStoreFile(t, other, "m.gguf", []byte("other"))
	// The provider flips after the gate's single resolution: the gated store is
	// the default, while any LATER re-resolution would find the configured one.
	calls := 0
	SetModelStoreConfigProvider(func() services.ModelStoreConfig {
		calls++
		if calls == 1 {
			return services.ModelStoreConfig{}
		}
		return storeCfg("llamacpp", other)
	})
	if _, err := (&ModelCacheEvictHandler{}).Execute(JobContext{}, makeJob(map[string]string{"engine": "llamacpp", "model_name": "m.gguf"})); err != nil {
		t.Fatalf("evict: %v", err)
	}
	if _, err := os.Stat(filepath.Join(def, "m.gguf")); !os.IsNotExist(err) {
		t.Fatalf("the gated store's file must be deleted, stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(other, "m.gguf")); err != nil {
		t.Fatalf("a re-resolved directory must stay untouched: %v", err)
	}
}

// TestPullRefusesToDownloadADefaultBranchUnderAPin (#2238): when the repo tree
// is unreachable an owned flat store must not download the default branch
// past a payload revision or sha256 pin it cannot honor.
func TestPullRefusesToDownloadADefaultBranchUnderAPin(t *testing.T) {
	root := newJobStore(t)
	useModelStore(t, storeCfg("llamacpp", root), nil, errors.New("offline"))
	h := &ModelCachePullHandler{}
	for _, extra := range []map[string]string{
		{"revision": "main"},
		{"sha256": `{"m.gguf":"` + strings.Repeat("a", 64) + `"}`},
	} {
		_, err := h.Execute(JobContext{}, pullJob("llamacpp", "org/repo", extra))
		if err == nil || !strings.Contains(err.Error(), "pin") || strings.Contains(err.Error(), "no HuggingFace CLI") {
			t.Fatalf("extra %v: err = %v, want a refusal naming the pin, before any downloader", extra, err)
		}
		// The description must match what the payload actually pins (#2238): a
		// sha256-only pin must not claim a pinned revision.
		if _, pinned := extra["revision"]; pinned {
			if !strings.Contains(err.Error(), `revision "main"`) {
				t.Errorf("extra %v: err = %v, want the revision named", extra, err)
			}
		} else if strings.Contains(err.Error(), "revision") || !strings.Contains(err.Error(), "sha256 pin") {
			t.Errorf("extra %v: err = %v, want a sha256-only pin description", extra, err)
		}
	}
}

// TestPullWithoutAStoreRefusesPinnedPayloads (#2238): revision and sha256 are
// silently ignored against the Citadel-owned default store, so a payload that
// pins either must be refused rather than served from an unpinned download.
func TestPullWithoutAStoreRefusesPinnedPayloads(t *testing.T) {
	useModelStore(t, services.ModelStoreConfig{}, []hfTreeEntry{{Type: "file", Path: "m.gguf", Size: 10}}, nil)
	h := &ModelCachePullHandler{}
	for _, job := range []*nexus.Job{
		pullJob("llamacpp", "org/repo", map[string]string{"revision": "main"}),
		pullJob("llamacpp", "org/repo", map[string]string{"sha256": `{"m.gguf":"` + strings.Repeat("0", 64) + `"}`}),
		pullJob("llamacpp", "org/repo:Q4_K_M", map[string]string{"revision": "main"}),
		pullJob("bonsai", "x", map[string]string{"revision": "main"}),
	} {
		_, err := h.Execute(JobContext{}, job)
		if err == nil || !strings.Contains(err.Error(), "model_store") {
			t.Errorf("job %v: err = %v, want a refusal naming model_store", job.Payload, err)
		}
	}
}

func TestLlamaCppCacheDirFollowsTheResolvedStore(t *testing.T) {
	root := newJobStore(t)
	def := useModelStore(t, services.ModelStoreConfig{}, nil, nil)
	if got := llamaCppCacheDir(); got != def {
		t.Fatalf("unset: %s, want the default %s", got, def)
	}
	SetModelStoreConfigProvider(func() services.ModelStoreConfig { return storeCfg("llamacpp", root) })
	want, _ := filepath.EvalSymlinks(root)
	if got := llamaCppCacheDir(); got != want {
		t.Fatalf("configured: %s, want %s", got, want)
	}
	SetModelStoreConfigProvider(func() services.ModelStoreConfig { return storeCfg("llamacpp", "relative") })
	if got := llamaCppCacheDir(); got != def {
		t.Fatalf("refused store must fall back to the default for read-only callers, got %s", got)
	}
}

const modelStoreManifest = `node:
  name: existing-node
services:
  - name: llamacpp
    compose_file: ./services/llamacpp.yml
model_store:
  llamacpp: /srv/models/llamacpp
model_store_allow_foreign_owner:
  - llamacpp
`

// TestUpdateManifest_PreservesModelStore is the #528/#850 field-drop guard for
// the new top-level keys: APPLY_DEVICE_CONFIG rewrites the whole citadel.yaml
// through CitadelManifest.
func TestUpdateManifest_PreservesModelStore(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "citadel.yaml")
	if err := os.WriteFile(path, []byte(modelStoreManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := NewConfigHandler(dir).updateManifest(dir, &DeviceConfig{DeviceName: "existing-node"}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	var got CitadelManifest
	if err := yaml.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.ModelStore["llamacpp"] != "/srv/models/llamacpp" || len(got.ModelStoreAllowForeignOwner) != 1 || got.ModelStoreAllowForeignOwner[0] != "llamacpp" {
		t.Fatalf("model_store did not survive APPLY_DEVICE_CONFIG:\n%s", data)
	}
	cfg := modelStoreConfigFromManifestFile(path)
	if cfg.Roots["llamacpp"] != "/srv/models/llamacpp" || !slices.Contains(cfg.AllowForeignOwner, "llamacpp") {
		t.Fatalf("modelStoreConfigFromManifestFile = %+v", cfg)
	}
}

func TestComposeEnvForEngineStartModelStore(t *testing.T) {
	root := newJobStore(t)
	want, _ := filepath.EvalSymlinks(root)
	dir := t.TempDir()
	h := &ServiceHandler{ConfigDir: dir, WorkspaceDir: t.TempDir()}

	// Unset: explicit empty entries, so the compose default renders the old mount.
	t.Setenv(services.EnvLlamacppModelStore, "/etc")
	env, err := h.composeEnvForEngineStart("llamacpp", "", nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if v, n := lastEnv(env, services.EnvLlamacppModelStore); v != "" || n != 1 {
		t.Fatalf("unset: path = %q (x%d)", v, n)
	}

	manifest := "services:\n  - name: llamacpp\nmodel_store:\n  llamacpp: " + root + "\n"
	if err := os.WriteFile(filepath.Join(dir, "citadel.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	env, err = h.composeEnvForEngineStart("llamacpp", "", nil, nil, nil, []string{"--jinja"})
	if err != nil {
		t.Fatal(err)
	}
	if v, n := lastEnv(env, services.EnvLlamacppModelStore); v != want || n != 1 {
		t.Fatalf("configured: path = %q (x%d), want %q", v, n, want)
	}
	if v, _ := lastEnv(env, services.EnvLlamacppModelStoreMode); v != "" {
		t.Fatalf("an owned store must not be mounted read-only, mode = %q", v)
	}
	if env[len(env)-1] != services.EnvLlamacppExtraArgs+"=--jinja" {
		t.Fatalf("extra args must stay the final entry, got %q", env[len(env)-1])
	}

	// A refused store fails the strict start.
	bad := "services:\n  - name: llamacpp\nmodel_store:\n  llamacpp: relative\n"
	if err := os.WriteFile(filepath.Join(dir, "citadel.yaml"), []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.composeEnvForEngineStart("llamacpp", "", nil, nil, nil, nil); !errors.Is(err, services.ErrModelStoreRefused) {
		t.Fatalf("err = %v, want the store refusal", err)
	}
	// ...while the best-effort helper degrades to the default mount and reports.
	env, err = modelStoreComposeEnvFromManifest([]string{services.EnvLlamacppModelStore + "=/etc"}, filepath.Join(dir, "citadel.yaml"), "llamacpp")
	if !errors.Is(err, services.ErrModelStoreRefused) {
		t.Fatalf("best-effort err = %v", err)
	}
	if v, _ := lastEnv(env, services.EnvLlamacppModelStore); v != "" {
		t.Fatalf("a refused store must never reach the mount, got %q", v)
	}
}

func lastEnv(env []string, key string) (string, int) {
	val, n := "", 0
	for _, e := range env {
		if k, v, _ := strings.Cut(e, "="); k == key {
			val, n = v, n+1
		}
	}
	return val, n
}

func TestRequireComposeConsumesModelStore(t *testing.T) {
	dir := t.TempDir()
	servicesDir := filepath.Join(dir, "services")
	if err := os.MkdirAll(servicesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(servicesDir, "llamacpp.yml")
	h := &ServiceHandler{ConfigDir: dir, gpuCount: func() int { return 1 }}

	if err := os.WriteFile(path, []byte(services.ServiceMap["llamacpp"]), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.requireComposeConsumesModelStore("llamacpp", path); err != nil {
		t.Fatalf("current template refused: %v", err)
	}

	// A pre-#2203 template citadel itself wrote is upgraded in place.
	old := strings.Replace(services.ServiceMap["llamacpp"],
		`"${CITADEL_LLAMACPP_MODEL_STORE:-~/citadel-cache/llamacpp}:/models${CITADEL_LLAMACPP_MODEL_STORE_MODE:+:ro}"`,
		"~/citadel-cache/llamacpp:/models", 1)
	if old == services.ServiceMap["llamacpp"] {
		t.Fatal("fixture did not revert the mount line")
	}
	sum := sha256.Sum256([]byte(old))
	oldHash := hex.EncodeToString(sum[:])
	services.KnownComposeHashes["llamacpp"][oldHash] = true
	t.Cleanup(func() { delete(services.KnownComposeHashes["llamacpp"], oldHash) })
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.requireComposeConsumesModelStore("llamacpp", path); err != nil {
		t.Fatalf("unedited stale template must be refreshed: %v", err)
	}
	if got, _ := os.ReadFile(path); !services.ComposeConsumesModelStore(string(got), "llamacpp") {
		t.Fatal("stale template was not upgraded in place")
	}

	// A hand-edited file is refused and left byte-identical.
	edited := old + "# operator edit\n"
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.requireComposeConsumesModelStore("llamacpp", path); err == nil || !strings.Contains(err.Error(), "model_store") {
		t.Fatalf("hand-edited file must be refused: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != edited {
		t.Fatal("hand-edited file was modified")
	}
}
