package services

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func touchGGUF(t *testing.T, dir string, rels ...string) {
	t.Helper()
	for _, r := range rels {
		p := filepath.Join(dir, filepath.FromSlash(r))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("GGUF"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestResolveGGUFModelSingleFile(t *testing.T) {
	dir := t.TempDir()
	touchGGUF(t, dir, "Qwen3-8B-Q4_K_M.gguf")
	for _, ref := range []string{"Qwen3-8B-Q4_K_M.gguf", "Qwen3-8B-Q4_K_M", "Q4_K_M", "Qwen3-8B:Q4_K_M"} {
		got, err := ResolveGGUFModel(dir, ref, nil)
		if err != nil || got != "Qwen3-8B-Q4_K_M.gguf" {
			t.Errorf("ref %q = %q, %v", ref, got, err)
		}
	}
}

func TestResolveGGUFModelShardedPicksFirstShard(t *testing.T) {
	dir := t.TempDir()
	touchGGUF(t, dir,
		"UD-Q4_K_XL/Big-UD-Q4_K_XL-00001-of-00003.gguf",
		"UD-Q4_K_XL/Big-UD-Q4_K_XL-00002-of-00003.gguf",
		"UD-Q4_K_XL/Big-UD-Q4_K_XL-00003-of-00003.gguf",
		"mmproj-F16.gguf")
	want := "UD-Q4_K_XL/Big-UD-Q4_K_XL-00001-of-00003.gguf"
	for _, ref := range []string{"UD-Q4_K_XL", "Q4_K_XL", "Big-UD-Q4_K_XL", want} {
		got, err := ResolveGGUFModel(dir, ref, nil)
		if err != nil || got != want {
			t.Errorf("ref %q = %q, %v; want %q", ref, got, err, want)
		}
	}
	// Naming a later shard is refused with a pointer at the first.
	_, err := ResolveGGUFModel(dir, "UD-Q4_K_XL/Big-UD-Q4_K_XL-00002-of-00003.gguf", nil)
	if err == nil || !strings.Contains(err.Error(), "00001-of-00003") {
		t.Errorf("later shard: %v", err)
	}
}

func TestResolveGGUFModelIncompleteSet(t *testing.T) {
	dir := t.TempDir()
	touchGGUF(t, dir, "m-00001-of-00003.gguf", "m-00003-of-00003.gguf")
	if _, err := ResolveGGUFModel(dir, "m", nil); !errors.Is(err, ErrGGUFIncomplete) {
		t.Errorf("scan: %v", err)
	}
	if _, err := ResolveGGUFModel(dir, "m-00001-of-00003.gguf", nil); !errors.Is(err, ErrGGUFIncomplete) {
		t.Errorf("exact: %v", err)
	}
}

// TestResolveGGUFModelIncompleteDottedShardedSet: a model name containing a dot
// (Qwen2.5-7B) must still be recognised as an incomplete sharded set, at the
// store root and in a subdirectory, however the quantization is named.
func TestResolveGGUFModelIncompleteDottedShardedSet(t *testing.T) {
	dir := t.TempDir()
	first := "Qwen2.5-7B-Q4_K_M-00001-of-00002.gguf"
	touchGGUF(t, dir, first, "Repo/"+first)
	for _, ref := range []string{"Q4_K_M", "Qwen2.5-7B:Q4_K_M", "Repo:Q4_K_M"} {
		if _, err := ResolveGGUFModel(dir, ref, nil); !errors.Is(err, ErrGGUFIncomplete) {
			t.Errorf("ref %q: err = %v, want ErrGGUFIncomplete", ref, err)
		}
	}
}

func TestResolveGGUFModelTwoQuantsAmbiguousUnlessNamed(t *testing.T) {
	dir := t.TempDir()
	touchGGUF(t, dir, "Repo/Repo-Q4_K_M.gguf", "Repo/Repo-Q8_0.gguf")
	_, err := ResolveGGUFModel(dir, "Repo", nil)
	if !errors.Is(err, ErrGGUFAmbiguous) {
		t.Fatalf("want ambiguous, got %v", err)
	}
	for _, c := range []string{"Repo/Repo-Q4_K_M.gguf", "Repo/Repo-Q8_0.gguf"} {
		if !strings.Contains(err.Error(), c) {
			t.Errorf("candidates missing %s: %v", c, err)
		}
	}
	// The deploy path gets an actionable hint: name the quant or filter the pull.
	for _, hint := range []string{"<repo>:<QUANT>", "allow_patterns"} {
		if !strings.Contains(err.Error(), hint) {
			t.Errorf("ambiguity error missing deploy hint %q: %v", hint, err)
		}
	}
	for ref, want := range map[string]string{
		"Repo:Q8_0":   "Repo/Repo-Q8_0.gguf",
		"Repo:q4_k_m": "Repo/Repo-Q4_K_M.gguf",
	} {
		got, err := ResolveGGUFModel(dir, ref, nil)
		if err != nil || got != want {
			t.Errorf("ref %q = %q, %v; want %q", ref, got, err, want)
		}
	}
	// A quantization that is only a prefix of another token does not match.
	if _, err := ResolveGGUFModel(dir, "Repo:Q4_K", nil); !errors.Is(err, ErrGGUFNotFound) {
		t.Errorf("Q4_K prefix: %v", err)
	}
}

func TestResolveGGUFModelRepoLookup(t *testing.T) {
	dir := t.TempDir()
	touchGGUF(t, dir, "a-Q4_K_M.gguf", "a-Q8_0.gguf", "other-Q4_K_M.gguf")
	repo := func(name string) []string {
		if name == "org/a-GGUF" {
			return []string{"a-Q4_K_M.gguf", "a-Q8_0.gguf"}
		}
		return nil
	}
	if _, err := ResolveGGUFModel(dir, "org/a-GGUF", repo); !errors.Is(err, ErrGGUFAmbiguous) {
		t.Errorf("repo both quants: %v", err)
	}
	got, err := ResolveGGUFModel(dir, "org/a-GGUF:Q8_0", repo)
	if err != nil || got != "a-Q8_0.gguf" {
		t.Errorf("repo quant = %q, %v", got, err)
	}
}

func TestResolveGGUFModelRefusesTraversalAndAbsolute(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	touchGGUF(t, outside, "secret.gguf")
	touchGGUF(t, dir, "ok.gguf")
	for _, ref := range []string{
		"../x.gguf", "a/../../x.gguf", "/etc/passwd.gguf", "a//b.gguf", "./ok.gguf",
		"..", "ok.gguf/", `a\b.gguf`, "ok gguf", "ok$HOME.gguf", "",
		"ok\n.gguf", "ok\nfoo", "ok'x.gguf", `ok"x.gguf`, "-flag.gguf", "-x", "a+b.gguf", "a+b", filepath.ToSlash(filepath.Join(outside, "secret.gguf")),
	} {
		if _, err := ResolveGGUFModel(dir, ref, nil); err == nil {
			t.Errorf("ref %q was accepted", ref)
		}
	}
	if _, err := ResolveGGUFModel(dir, "../x.gguf", nil); !errors.Is(err, ErrGGUFOutsideStore) {
		t.Errorf("traversal error class: %v", err)
	}
}

func TestResolveGGUFModelSymlinkEscapeRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on windows")
	}
	dir := t.TempDir()
	outside := t.TempDir()
	touchGGUF(t, outside, "secret.gguf", "d/inner.gguf")
	touchGGUF(t, dir, "real.gguf")
	if err := os.Symlink(filepath.Join(outside, "secret.gguf"), filepath.Join(dir, "link.gguf")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "d"), filepath.Join(dir, "linkdir")); err != nil {
		t.Fatal(err)
	}
	// A relative link that stays inside the store is fine.
	if err := os.Symlink("real.gguf", filepath.Join(dir, "alias.gguf")); err != nil {
		t.Fatal(err)
	}

	if _, err := ResolveGGUFModel(dir, "link.gguf", nil); !errors.Is(err, ErrGGUFOutsideStore) {
		t.Errorf("file symlink escape: %v", err)
	}
	if _, err := ResolveGGUFModel(dir, "linkdir/inner.gguf", nil); !errors.Is(err, ErrGGUFOutsideStore) {
		t.Errorf("dir symlink escape: %v", err)
	}
	// The scan never offers an escaping link as a candidate.
	if _, err := ResolveGGUFModel(dir, "secret", nil); !errors.Is(err, ErrGGUFNotFound) {
		t.Errorf("scan must not follow escapes: %v", err)
	}
	if got, err := ResolveGGUFModel(dir, "alias.gguf", nil); err != nil || got != "alias.gguf" {
		t.Errorf("in-store symlink = %q, %v", got, err)
	}
}

func TestResolveGGUFModelMissingStoreAndFile(t *testing.T) {
	if _, err := ResolveGGUFModel(filepath.Join(t.TempDir(), "nope"), "x.gguf", nil); !errors.Is(err, ErrGGUFNotFound) {
		t.Errorf("missing store: %v", err)
	}
	dir := t.TempDir()
	if _, err := ResolveGGUFModel(dir, "x.gguf", nil); !errors.Is(err, ErrGGUFNotFound) {
		t.Errorf("missing file: %v", err)
	}
	touchGGUF(t, dir, "only.gguf")
	if _, err := ResolveGGUFModel(dir, "only.gguf:Q4", nil); !errors.Is(err, ErrGGUFInvalidRef) {
		t.Errorf("file plus quant: %v", err)
	}
}

func TestIsModelFileEngine(t *testing.T) {
	for name, want := range map[string]bool{"llamacpp": true, "llamampere": true, "bonsai": true, "basalt": true, "vllm": false, "ollama": false} {
		if IsModelFileEngine(name) != want {
			t.Errorf("IsModelFileEngine(%q) != %v", name, want)
		}
	}
	// Every GGUF engine must be a gguf-dir cache family, so the store resolved
	// here is the one the compose file mounts at /models.
	for name := range modelFileExts {
		if EngineCacheDirs[name].Family != CacheFamilyGGUFDir {
			t.Errorf("%s is not a gguf-dir engine", name)
		}
	}
}

func TestResolveGGUFModelUnrelatedIncompleteSetDoesNotMaskNotFound(t *testing.T) {
	dir := t.TempDir()
	touchGGUF(t, dir, "bar-00001-of-00003.gguf", "bar-00003-of-00003.gguf", "ok-Q4_K_M.gguf")
	_, err := ResolveGGUFModel(dir, "foo", nil)
	if !errors.Is(err, ErrGGUFNotFound) || errors.Is(err, ErrGGUFIncomplete) {
		t.Errorf("unrelated incomplete set: %v", err)
	}
	if _, err := ResolveGGUFModel(dir, "bar", nil); !errors.Is(err, ErrGGUFIncomplete) {
		t.Errorf("the incomplete set itself: %v", err)
	}
	if _, err := ResolveGGUFModel(dir, "bar:Q4_K_M", nil); errors.Is(err, ErrGGUFIncomplete) {
		t.Errorf("a quantization the partial set does not carry: %v", err)
	}
}

func TestResolveGGUFModelScanBoundCountsDirectories(t *testing.T) {
	dir := t.TempDir()
	touchGGUF(t, dir, "m-Q4_K_M.gguf")
	for i := 0; i <= ggufScanMaxEntries; i++ {
		if err := os.Mkdir(filepath.Join(dir, "d"+strconv.Itoa(i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_, err := ResolveGGUFModel(dir, "m", nil)
	if !errors.Is(err, ErrGGUFScanBound) {
		t.Fatalf("directories past the bound: %v", err)
	}
	// An exact path still resolves past the bound.
	if got, err := ResolveGGUFModel(dir, "m-Q4_K_M.gguf", nil); err != nil || got != "m-Q4_K_M.gguf" {
		t.Errorf("exact path past the bound = %q, %v", got, err)
	}
}

// TestResolveGGUFModelRepoLookupNarrowsTheScan (#2238): a repo-id reference
// must not walk the whole store before narrowing to the repo's files -- a
// large shared hub cache around the repo must not hit the scan bound.
func TestResolveGGUFModelRepoLookupNarrowsTheScan(t *testing.T) {
	dir := t.TempDir()
	const commit = "0123456789abcdef0123456789abcdef01234567"
	rel := "models--org--repo/snapshots/" + commit + "/m-Q4_K_M.gguf"
	snapDir := filepath.Join(dir, filepath.FromSlash(filepath.Dir(rel)))
	if err := os.MkdirAll(snapDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snapDir, "m-Q4_K_M.gguf"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A shared hub cache far past the scan bound around the repo.
	for i := 0; i <= ggufScanMaxEntries; i++ {
		if err := os.Mkdir(filepath.Join(dir, "hub-"+strconv.Itoa(i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ResolveGGUFModel(dir, "org/repo", func(string) []string { return []string{rel} })
	if err != nil || got != rel {
		t.Fatalf("repo lookup past the scan bound = %q, %v", got, err)
	}
}

// TestResolveGGUFModelRepoLookupNestedDirsScanOnce (#2238): narrowing to the
// repo's directories must not scan a directory twice when one is nested
// inside another (duplicate units would corrupt the ambiguity count).
func TestResolveGGUFModelRepoLookupNestedDirsScanOnce(t *testing.T) {
	dir := t.TempDir()
	touchGGUF(t, dir, "a/m-Q4_K_M.gguf")
	if err := os.MkdirAll(filepath.Join(dir, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a", "b", "m-Q8_0.gguf"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	files := []string{"a/m-Q4_K_M.gguf", "a/b/m-Q8_0.gguf"}
	_, err := ResolveGGUFModel(dir, "org/repo", func(string) []string { return files })
	if !errors.Is(err, ErrGGUFAmbiguous) {
		t.Fatalf("err = %v, want ambiguity over exactly the two repo files", err)
	}
	if !strings.Contains(err.Error(), "matches 2 models") || !strings.Contains(err.Error(), "a/b/m-Q8_0.gguf") {
		t.Errorf("err = %v, want both files listed exactly once", err)
	}
}

// TestResolveGGUFModelRepoLookupRootFileAndNestedGGUF (#2238): a repo whose
// files mix a root-level non-GGUF file with one nested GGUF must resolve the
// nested file; narrowing to ["."] alone would miss it, so the walk covers the
// whole store once.
func TestResolveGGUFModelRepoLookupRootFileAndNestedGGUF(t *testing.T) {
	dir := t.TempDir()
	rel := "sub/m-Q4_K_M.gguf"
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("readme"), 0o644); err != nil {
		t.Fatal(err)
	}
	files := []string{"README.md", rel}
	got, err := ResolveGGUFModel(dir, "org/repo", func(string) []string { return files })
	if err != nil || got != rel {
		t.Fatalf("root-file plus nested GGUF = %q, %v; want %q without ambiguity", got, err, rel)
	}
}

func TestResolveGGUFModelExactMmprojRefused(t *testing.T) {
	dir := t.TempDir()
	touchGGUF(t, dir, "mmproj-F16.gguf", "sub/MMPROJ-x.gguf")
	for _, ref := range []string{"mmproj-F16.gguf", "sub/MMPROJ-x.gguf"} {
		if _, err := ResolveGGUFModel(dir, ref, nil); !errors.Is(err, ErrGGUFInvalidRef) {
			t.Errorf("%s: %v", ref, err)
		}
	}
}

func TestResolveGGUFModelStatErrorLabels(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks and modes differ on windows")
	}
	dir := t.TempDir()
	touchGGUF(t, dir, "ok.gguf")
	if err := os.Symlink("loop-b.gguf", filepath.Join(dir, "loop-a.gguf")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("loop-a.gguf", filepath.Join(dir, "loop-b.gguf")); err != nil {
		t.Fatal(err)
	}
	_, err := ResolveGGUFModel(dir, "loop-a.gguf", nil)
	if err == nil || errors.Is(err, ErrGGUFOutsideStore) {
		t.Errorf("symlink loop must not be reported as outside the store: %v", err)
	}
	if os.Geteuid() != 0 {
		sub := filepath.Join(dir, "locked")
		touchGGUF(t, sub, "x.gguf")
		if err := os.Chmod(sub, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(sub, 0o755) })
		_, err := ResolveGGUFModel(dir, "locked/x.gguf", nil)
		if err == nil || errors.Is(err, ErrGGUFOutsideStore) || !strings.Contains(err.Error(), "permission") {
			t.Errorf("permission error mislabeled: %v", err)
		}
	}
}

func TestResolveGGUFModelSetsCompanionsAside(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"M-ATX.gguf", "M-Dflash2-Q5_K_M.gguf", "m_ple_q8_0.gguf"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("GGUF"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	all := func(string) []string { return []string{"M-ATX.gguf", "M-Dflash2-Q5_K_M.gguf", "m_ple_q8_0.gguf"} }
	for ref, want := range map[string]string{
		"org/repo":              "M-ATX.gguf",
		"org/repo:Q5_K_M":       "M-Dflash2-Q5_K_M.gguf", // only the companion matches
		"M-Dflash2-Q5_K_M.gguf": "M-Dflash2-Q5_K_M.gguf",
	} {
		if got, err := ResolveGGUFModel(dir, ref, all); err != nil || got != want {
			t.Errorf("%s = %q, %v; want %q", ref, got, err, want)
		}
	}
	// "ple" only counts as a whole token.
	if isGGUFCompanion("Apple-Simple-Q4_K_M.gguf") {
		t.Error("a name merely containing ple was treated as a companion")
	}
}
