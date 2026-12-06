package services

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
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
		"..", "ok.gguf/", `a\b.gguf`, "ok gguf", "ok$HOME.gguf", "", filepath.ToSlash(filepath.Join(outside, "secret.gguf")),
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

func TestIsGGUFModelEngine(t *testing.T) {
	for name, want := range map[string]bool{"llamacpp": true, "bonsai": true, "vllm": false, "ollama": false} {
		if IsGGUFModelEngine(name) != want {
			t.Errorf("IsGGUFModelEngine(%q) != %v", name, want)
		}
	}
	// Every GGUF engine must be a gguf-dir cache family, so the store resolved
	// here is the one the compose file mounts at /models.
	for name := range ggufModelEngines {
		if EngineCacheDirs[name].Family != CacheFamilyGGUFDir {
			t.Errorf("%s is not a gguf-dir engine", name)
		}
	}
}
