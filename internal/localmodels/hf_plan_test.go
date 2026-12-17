package localmodels

import (
	"strings"
	"testing"
)

func TestParseHFModelRef(t *testing.T) {
	for _, tc := range []struct {
		input    string
		repo     string
		revision string
	}{
		{input: "example/model-GGUF", repo: "example/model-GGUF"},
		{input: "https://huggingface.co/example/model-GGUF", repo: "example/model-GGUF"},
		{input: "https://huggingface.co/example/model-GGUF/", repo: "example/model-GGUF"},
		{input: "https://huggingface.co/example/model-GGUF/blob/main/model-Q4_K_M.gguf", repo: "example/model-GGUF"},
		{input: "https://huggingface.co/example/model-GGUF/resolve/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/model.gguf?download=true", repo: "example/model-GGUF", revision: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		{input: "https://huggingface.co.evil.test/example/model-GGUF"},
		{input: "http://huggingface.co/example/model-GGUF"},
		{input: "https://user@huggingface.co/example/model-GGUF"},
		{input: "https://huggingface.co/example/model-GGUF/resolve/main/../file.gguf"},
		{input: "example/../model-GGUF"},
		{input: "example/model-GGUF?revision=main"},
	} {
		got, err := ParseHFModelRef(tc.input)
		if tc.repo == "" {
			if err == nil {
				t.Errorf("ParseHFModelRef(%q) accepted %q", tc.input, got.Repo)
			}
			continue
		}
		wantRevision := tc.revision
		if wantRevision == "" {
			wantRevision = "main"
		}
		if err != nil || got.Repo != tc.repo || got.Revision != wantRevision {
			t.Errorf("ParseHFModelRef(%q) = %+v, %v", tc.input, got, err)
		}
	}
}

func TestSelectGGUFFilesIncludesShardsAndUniqueProjector(t *testing.T) {
	digest := strings.Repeat("a", 64)
	entries := []HFFile{
		{Path: "UD-Q4_K_M/Qwen-UD-Q4_K_M-00002-of-00002.gguf", Size: 10, SHA256: digest},
		{Path: "UD-Q4_K_M/Qwen-UD-Q4_K_M-00001-of-00002.gguf", Size: 20, SHA256: digest},
		{Path: "Qwen-UD-Q4_K_M_L.gguf", Size: 30, SHA256: digest},
		{Path: "mmproj-F16.gguf", Size: 5, SHA256: digest},
		{Path: "mmproj-F32.gguf", Size: 10, SHA256: digest},
	}
	got, err := SelectGGUFFiles(entries, "UD-Q4_K_M")
	if err != nil || len(got) != 3 {
		t.Fatalf("SelectGGUFFiles() = %+v, %v", got, err)
	}
	if got[0].Path != entries[1].Path || got[1].Path != entries[0].Path || got[2].Path != entries[3].Path {
		t.Fatalf("selected wrong files: %+v", got)
	}
}

func TestSelectGGUFFilesRejectsUnsafeOrUnverifiedPaths(t *testing.T) {
	digest := strings.Repeat("a", 64)
	for _, tc := range []HFFile{
		{Path: "../Q4_K_M.gguf", Size: 1, SHA256: digest},
		{Path: "Q4_K_M.gguf", Size: 1},
		{Path: "Q4_K_M.gguf", Size: 0, SHA256: digest},
		{Path: `C:\Q4_K_M.gguf`, Size: 1, SHA256: digest},
		{Path: "CON/Q4_K_M.gguf", Size: 1, SHA256: digest},
		{Path: "NUL/Q4_K_M.gguf", Size: 1, SHA256: digest},
		{Path: "bad?/Q4_K_M.gguf", Size: 1, SHA256: digest},
	} {
		if got, err := SelectGGUFFiles([]HFFile{tc}, "Q4_K_M"); err == nil {
			t.Errorf("accepted unsafe entry: %+v", got)
		}
	}
}

func TestSelectGGUFFilesRejectsMalformedLFSOIDWithValidGitSHA1(t *testing.T) {
	gitSHA1 := strings.Repeat("b", 40)
	for _, oid := range []string{
		"x/../../../escape",
		strings.Repeat("a", 63),
		strings.Repeat("g", 64),
	} {
		entry := HFFile{Path: "model-Q4_K_M.gguf", Size: 1, SHA256: oid, GitSHA1: gitSHA1}
		if got, err := SelectGGUFFiles([]HFFile{entry}, "Q4_K_M"); err == nil {
			t.Errorf("accepted malformed LFS oid %q: %+v", oid, got)
		}
	}

	entry := HFFile{Path: "model-Q4_K_M.gguf", Size: 1, GitSHA1: gitSHA1}
	if _, err := SelectGGUFFiles([]HFFile{entry}, "Q4_K_M"); err != nil {
		t.Fatalf("rejected valid Git SHA1 without LFS oid: %v", err)
	}
}

func TestSelectGGUFFilesRequiresCompleteShardSet(t *testing.T) {
	digest := strings.Repeat("a", 64)
	first := HFFile{Path: "Qwen-UD-Q4_K_M-00001-of-00002.gguf", Size: 10, SHA256: digest}
	if _, err := SelectGGUFFiles([]HFFile{first}, "UD-Q4_K_M"); err == nil {
		t.Fatal("accepted one of two shards")
	}
	second := HFFile{Path: "Qwen-UD-Q4_K_M-00002-of-00002.gguf", Size: 10, SHA256: digest}
	if _, err := SelectGGUFFiles([]HFFile{first, second}, "UD-Q4_K_M"); err != nil {
		t.Fatal(err)
	}
}
