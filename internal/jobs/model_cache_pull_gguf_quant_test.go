// internal/jobs/model_cache_pull_gguf_quant_test.go
//
// aceteam-ai/citadel-cli#2230: a MODEL_CACHE_PULL for one quantization of a
// multi-quant GGUF repo must pull exactly that quantization's files, and the
// cache index must stay keyed by the bare repo id so a later SERVICE_START of
// the same repo:QUANT resolves one file.
package jobs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/compose"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/services"
)

func TestSelectGGUFQuantPaths(t *testing.T) {
	tests := []struct {
		name    string
		quant   string
		entries []hfTreeEntry
		want    []string
	}{
		{
			name:  "sharded quant in a subdirectory selects every shard",
			quant: "Q4_K_M",
			entries: []hfTreeEntry{
				{Type: "file", Path: "Q4_K_M/Big-Q4_K_M-00001-of-00002.gguf"},
				{Type: "file", Path: "Q4_K_M/Big-Q4_K_M-00002-of-00002.gguf"},
				{Type: "file", Path: "Q8_0/Big-Q8_0.gguf"},
				{Type: "file", Path: "README.md"},
			},
			want: []string{"Q4_K_M/Big-Q4_K_M-00001-of-00002.gguf", "Q4_K_M/Big-Q4_K_M-00002-of-00002.gguf"},
		},
		{
			name:    "lowercase file name matches a mixed-case quant",
			quant:   "Q4_K_M",
			entries: []hfTreeEntry{{Type: "file", Path: "big-q4_k_m.gguf"}},
			want:    []string{"big-q4_k_m.gguf"},
		},
		{
			name:  "F16 does not select BF16 or mmproj",
			quant: "F16",
			entries: []hfTreeEntry{
				{Type: "file", Path: "m-BF16.gguf"},
				{Type: "file", Path: "m-F16.gguf"},
				{Type: "file", Path: "mmproj-F16.gguf"},
			},
			want: []string{"m-F16.gguf"},
		},
		{
			name:  "Q4_XS does not select IQ4_XS",
			quant: "Q4_XS",
			entries: []hfTreeEntry{
				{Type: "file", Path: "m-IQ4_XS.gguf"},
				{Type: "file", Path: "m-Q4_XS.gguf"},
			},
			want: []string{"m-Q4_XS.gguf"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := selectGGUFQuantPaths(JobContext{}, "job", "org/repo", tt.quant, tt.entries)
			if err != nil {
				t.Fatalf("selectGGUFQuantPaths: %v", err)
			}
			if !equalStrs(got, tt.want) {
				t.Errorf("paths = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSelectGGUFQuantPathsRejectsMultipleUnits(t *testing.T) {
	tests := []struct {
		name       string
		quant      string
		paths      []string
		candidates []string
	}{
		{
			name:       "same quant in two directories",
			quant:      "Q4_K_M",
			paths:      []string{"m-Q4_K_M.gguf", "sub/m-Q4_K_M.gguf"},
			candidates: []string{"m-Q4_K_M", "sub/m-Q4_K_M"},
		},
		{
			name:       "model name matches two quantizations",
			quant:      "Big",
			paths:      []string{"Big-Q4_K_M.gguf", "Big-Q8_0.gguf"},
			candidates: []string{"Big-Q4_K_M", "Big-Q8_0"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entries := make([]hfTreeEntry, 0, len(tt.paths))
			for _, p := range tt.paths {
				entries = append(entries, hfTreeEntry{Type: "file", Path: p})
			}
			got, err := selectGGUFQuantPaths(JobContext{}, "job", "org/repo", tt.quant, entries)
			if !errors.Is(err, services.ErrGGUFAmbiguous) {
				t.Fatalf("paths = %v, err = %v; want ErrGGUFAmbiguous", got, err)
			}
			if got != nil {
				t.Errorf("paths = %v, want none before download", got)
			}
			for _, candidate := range tt.candidates {
				if !strings.Contains(err.Error(), candidate) {
					t.Errorf("error omits candidate %q: %v", candidate, err)
				}
			}
		})
	}
}

// TestSelectGGUFQuantPathsSkipsUnservableNames: a path outside the charset a
// persisted GGUF file may use can never be served, so it is never selected,
// never passed as an include, and never named in the log or the error.
func TestSelectGGUFQuantPathsSkipsUnservableNames(t *testing.T) {
	var logs []string
	ctx := JobContext{LogFn: func(level, msg string) { logs = append(logs, msg) }}
	entries := []hfTreeEntry{
		{Type: "file", Path: "x-Q4_K_M-*.gguf"},
		{Type: "file", Path: "x-Q4_K_M-[a].gguf"},
		{Type: "file", Path: "x-Q4_K_M-\x1b.gguf"},
		{Type: "file", Path: "a/../x-Q4_K_M.gguf"},
		{Type: "file", Path: "./x-Q4_K_M.gguf"},
		{Type: "file", Path: "y-Q4_K_M.gguf"},
	}
	got, err := selectGGUFQuantPaths(ctx, "job", "org/repo", "Q4_K_M", entries)
	if err != nil {
		t.Fatalf("selectGGUFQuantPaths: %v", err)
	}
	if !equalStrs(got, []string{"y-Q4_K_M.gguf"}) {
		t.Fatalf("paths = %v, want only the valid file", got)
	}

	cmd := BuildLlamaCppGGUFDownloadCommand("hf", "org/repo", "/models", got, nil)
	argv := strings.Join(cmd.Args, " ")
	if strings.ContainsAny(argv, "*[") {
		t.Errorf("include argv carries a glob or bracket: %s", argv)
	}

	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "5 repo file(s)") {
		t.Errorf("expected the skip count in the log, got %q", joined)
	}
	for _, bad := range []string{"x-Q4_K_M-*", "x-Q4_K_M-[a]", "\x1b", "a/../", "./x-Q4_K_M"} {
		if strings.Contains(joined, bad) {
			t.Errorf("log names an unservable path %q: %q", bad, joined)
		}
	}
}

// TestSelectGGUFQuantPathsNotFoundCapsAvailableList: a huge multi-quant tree
// must not flood the not-found error; it names the first 10 sorted files and
// how many were left out.
func TestSelectGGUFQuantPathsNotFoundCapsAvailableList(t *testing.T) {
	var entries []hfTreeEntry
	var names []string
	for i := 0; i < 13; i++ {
		p := fmt.Sprintf("m%02d-Q8_0.gguf", i)
		names = append(names, p)
		entries = append(entries, hfTreeEntry{Type: "file", Path: p})
	}
	_, err := selectGGUFQuantPaths(JobContext{}, "job", "org/repo", "Q4_K_M", entries)
	if !errors.Is(err, services.ErrGGUFNotFound) {
		t.Fatalf("err = %v, want ErrGGUFNotFound", err)
	}
	for i, p := range names {
		listed := strings.Contains(err.Error(), p)
		if i < 10 && !listed {
			t.Errorf("available list is missing %q: %v", p, err)
		}
		if i >= 10 && listed {
			t.Errorf("available list names %q past the cap: %v", p, err)
		}
	}
	if !strings.Contains(err.Error(), "(and 3 more)") {
		t.Errorf("available list is missing the omitted count: %v", err)
	}
}

// TestSelectGGUFQuantPathsNotFoundIsControlByteFree: the available-file list is
// built only from paths that passed the persisted-file charset, so a hostile
// tree cannot inject control bytes into the operator-facing error.
func TestSelectGGUFQuantPathsNotFoundIsControlByteFree(t *testing.T) {
	entries := []hfTreeEntry{
		{Type: "file", Path: "m-Q4_K_M.gguf"},
		{Type: "file", Path: "bad-Q6_K-\x1b[31m.gguf"},
	}
	_, err := selectGGUFQuantPaths(JobContext{}, "job", "org/repo", "Q6_K", entries)
	if err == nil {
		t.Fatal("expected a not-found error")
	}
	if !errors.Is(err, services.ErrGGUFNotFound) {
		t.Fatalf("err = %v, want ErrGGUFNotFound", err)
	}
	if strings.Contains(err.Error(), "\x1b") || strings.Contains(err.Error(), "[31m") {
		t.Errorf("error carries control bytes from an unservable path: %q", err)
	}
	if !strings.Contains(err.Error(), "m-Q4_K_M.gguf") {
		t.Errorf("error should list the valid available file: %v", err)
	}
	if !strings.Contains(err.Error(), "<repo>:<QUANT>") || !strings.Contains(err.Error(), "allow_patterns") {
		t.Errorf("error should carry the deploy hint: %v", err)
	}
}

// TestSelectGGUFQuantPathsShardWordsDoNotMatch: the shard suffix is stripped
// before the quant token match, so "00001" or "of" cannot select a sharded set.
func TestSelectGGUFQuantPathsShardWordsDoNotMatch(t *testing.T) {
	entries := []hfTreeEntry{
		{Type: "file", Path: "m-Q4_K_M-00001-of-00002.gguf"},
		{Type: "file", Path: "m-Q4_K_M-00002-of-00002.gguf"},
	}
	for _, quant := range []string{"00001", "of", "00002"} {
		if _, err := selectGGUFQuantPaths(JobContext{}, "job", "org/repo", quant, entries); !errors.Is(err, services.ErrGGUFNotFound) {
			t.Errorf("quant %q err = %v, want not found", quant, err)
		}
	}
}

// TestModelCachePullRejectsMalformedQuant pins that the repo:QUANT grammar is
// services' grammar: shell and glob characters are refused before any metadata
// fetch or download.
func TestModelCachePullRejectsMalformedQuant(t *testing.T) {
	for _, ref := range []string{
		"org/repo:Q4*",
		"org/repo:Q4[K]",
		"org/repo:Q4;K",
		"org/repo:Q4|K",
		"org/repo:Q4&K",
		"org/repo:Q4$K",
		"org/repo:Q4 K",
		"org/repo:Q4`K",
	} {
		_, err := (&ModelCachePullHandler{}).Execute(JobContext{}, makeJob(map[string]string{
			"model_name": ref,
			"engine":     "llamacpp",
		}))
		if !errors.Is(err, services.ErrGGUFInvalidRef) {
			t.Errorf("model_name %q: err = %v, want ErrGGUFInvalidRef", ref, err)
		}
	}
}

// TestPullQuantCustomStoreChecksOnlySelectedFiles exercises the #2231 custom
// store request path: a repo:QUANT pull asks only for that quantization's
// files, so an unrelated sibling quant missing from the store is not requested.
func TestPullQuantCustomStoreChecksOnlySelectedFiles(t *testing.T) {
	root := newJobStore(t)
	writeStoreFile(t, root, "m-Q4_K_M.gguf", []byte("12345"))
	tree := []hfTreeEntry{
		{Type: "file", Path: "m-Q4_K_M.gguf", Size: 5},
		{Type: "file", Path: "m-Q8_0.gguf", Size: 9},
	}
	useModelStore(t, storeCfg("llamacpp", root), tree, nil)

	out, err := (&ModelCachePullHandler{}).Execute(JobContext{}, pullJob("llamacpp", "org/repo:Q4_K_M", nil))
	if err != nil {
		t.Fatalf("only the selected quant must be checked: %v", err)
	}
	if !strings.Contains(string(out), "nothing downloaded") {
		t.Errorf("result = %s", out)
	}
}

// TestPullQuantHonorsIgnorePatterns: repo:QUANT replaces allow_patterns with
// the quantization's exact paths, but the payload's ignore_patterns still
// apply and can drop a selected file before it is requested or recorded.
func TestPullQuantHonorsIgnorePatterns(t *testing.T) {
	root := newJobStore(t)
	writeStoreFile(t, root, "m-Q4_K_M-00001-of-00002.gguf", []byte("12345"))
	tree := []hfTreeEntry{
		{Type: "file", Path: "m-Q4_K_M-00001-of-00002.gguf", Size: 5},
		{Type: "file", Path: "m-Q4_K_M-00002-of-00002.gguf", Size: 5},
	}
	useModelStore(t, storeCfg("llamacpp", root), tree, nil)

	out, err := (&ModelCachePullHandler{}).Execute(JobContext{}, pullJob("llamacpp", "org/repo:Q4_K_M", map[string]string{
		"ignore_patterns": `["*00002-of-00002.gguf"]`,
	}))
	if err != nil {
		t.Fatalf("a selected file rejected by ignore_patterns must not be requested: %v", err)
	}
	if !strings.Contains(string(out), "nothing downloaded") {
		t.Errorf("result = %s", out)
	}
}

func TestRecordLlamaCppCacheIndexRetainsEarlierQuantization(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{"m-Q4_K_M.gguf", "m-Q8_0.gguf"} {
		if err := os.WriteFile(filepath.Join(dir, p), []byte("GGUF"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tree := []hfTreeEntry{
		{Type: "file", Path: "m-Q4_K_M.gguf", Size: 4},
		{Type: "file", Path: "m-Q8_0.gguf", Size: 4},
	}
	origTree := hfRepoTreeFn
	hfRepoTreeFn = func(context.Context, string) ([]hfTreeEntry, error) { return tree, nil }
	t.Cleanup(func() { hfRepoTreeFn = origTree })
	store := withTestCacheIndex(t)

	recordLlamaCppCacheIndexEntry(JobContext{}, "q4", "llamacpp", "org/repo", []string{"m-Q4_K_M.gguf"}, nil, dir, nil, 4)
	recordLlamaCppCacheIndexEntry(JobContext{}, "q8", "llamacpp", "org/repo", []string{"m-Q8_0.gguf"}, nil, dir, nil, 8)

	entry, ok := store.Snapshot().Lookup(services.LlamaCppCacheDirName, "org/repo")
	if !ok {
		t.Fatal("cache index has no repo entry")
	}
	if want := []string{"m-Q4_K_M.gguf", "m-Q8_0.gguf"}; !equalStrs(entry.Files, want) {
		t.Fatalf("index files = %v, want %v", entry.Files, want)
	}
	repoFiles := func(name string) []string {
		if name == "org/repo" {
			return entry.Files
		}
		return nil
	}
	for _, quant := range []string{"Q4_K_M", "Q8_0"} {
		if _, err := services.ResolveGGUFModel(dir, "org/repo:"+quant, repoFiles); err != nil {
			t.Errorf("earlier or later quantization %q cannot be served: %v", quant, err)
		}
	}
	if _, err := services.ResolveGGUFModel(dir, "org/repo", repoFiles); !errors.Is(err, services.ErrGGUFAmbiguous) {
		t.Errorf("bare repo err = %v, want ErrGGUFAmbiguous", err)
	}
}

// TestPullQuantThenServiceStartServesOneFile is the #2230 acceptance case: a
// pull of repo:QUANT on a multi-quant tree downloads only that quantization's
// files, records the bare repo id in the cache index, and a SERVICE_START of
// the same repo:QUANT then resolves exactly one file (shard 00001).
func TestPullQuantThenServiceStartServesOneFile(t *testing.T) {
	h, cfg, llama, _ := newGGUFTestHandler(t)
	h.gpuCount = func() int { return 1 }
	h.externalEngineServingFn = func(context.Context, string, int) ([]string, bool) { return nil, false }

	_, writeExe := fakeBinDir(t)
	writeExe("hf", `dir=""
next=""
for a in "$@"; do
  if [ "$next" = "1" ]; then dir="$a"; next=""; continue; fi
  case "$a" in
    --local-dir) next=1 ;;
    --include=*)
      rel="${a#--include=}"
      echo GGUF > "$dir/$rel"
      ;;
  esac
done
exit 0
`)

	// The fake downloader's shell redirection needs these directories to exist;
	// creating them here also proves the pull writes only the selected files.
	if err := os.MkdirAll(filepath.Join(llama, "Q4_K_M"), 0o755); err != nil {
		t.Fatal(err)
	}

	tree := []hfTreeEntry{
		{Type: "file", Path: "Q4_K_M/Big-Q4_K_M-00001-of-00002.gguf", Size: 4},
		{Type: "file", Path: "Q4_K_M/Big-Q4_K_M-00002-of-00002.gguf", Size: 4},
		{Type: "file", Path: "Big-Q8_0.gguf", Size: 4},
		{Type: "file", Path: "mmproj-F16.gguf", Size: 4},
		{Type: "file", Path: "README.md", Size: 1},
	}
	origTree := hfRepoTreeFn
	hfRepoTreeFn = func(context.Context, string) ([]hfTreeEntry, error) { return tree, nil }
	t.Cleanup(func() { hfRepoTreeFn = origTree })

	store := withTestCacheIndex(t)

	var logs []string
	ctx := JobContext{LogFn: func(level, msg string) { logs = append(logs, msg) }}
	payload := map[string]string{
		"engine":         "llamacpp",
		"model_name":     "org/repo:Q4_K_M",
		"allow_patterns": `["*.gguf"]`,
	}
	if _, err := (&ModelCachePullHandler{}).Execute(ctx, makeJob(payload)); err != nil {
		t.Fatalf("pull: %v", err)
	}

	if !strings.Contains(strings.Join(logs, "\n"), "replaces the payload allow_patterns") {
		t.Errorf("expected a log saying the payload patterns were replaced, got:\n%s", strings.Join(logs, "\n"))
	}

	entry, ok := store.Snapshot().Lookup(services.LlamaCppCacheDirName, "org/repo")
	if !ok {
		t.Fatal("cache index has no entry keyed by the bare repo id")
	}
	wantFiles := []string{
		"Q4_K_M/Big-Q4_K_M-00001-of-00002.gguf",
		"Q4_K_M/Big-Q4_K_M-00002-of-00002.gguf",
	}
	if !equalStrs(entry.Files, wantFiles) {
		t.Errorf("cache index files = %v, want %v", entry.Files, wantFiles)
	}
	for _, unwanted := range []string{"Big-Q8_0.gguf", "mmproj-F16.gguf", "README.md"} {
		if _, err := os.Stat(filepath.Join(llama, unwanted)); err == nil {
			t.Errorf("pull downloaded %q, which is not part of Q4_K_M", unwanted)
		}
	}

	_, svcErr := h.Execute(JobContext{}, &nexus.Job{ID: "deploy", Type: "SERVICE_START",
		Payload: map[string]string{"service": "llamacpp", "model": "org/repo:Q4_K_M"}})
	if svcErr != nil && strings.Contains(svcErr.Error(), "cannot select model") {
		t.Fatalf("repo:QUANT refused after its own pull: %v", svcErr)
	}
	envPath := filepath.Join(cfg, "services", "llamacpp.env")
	got, ok := compose.ReadEnvVar(envPath, "LLAMACPP_MODEL")
	if !ok || got != wantFiles[0] {
		t.Errorf("persisted LLAMACPP_MODEL = %q, %v; want the first shard %q", got, ok, wantFiles[0])
	}
}
