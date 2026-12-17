package localmodels

import (
	"strings"
	"testing"
)

func TestCuratedCatalogLoadsAndValidates(t *testing.T) {
	models, err := Catalog()
	if err != nil {
		t.Fatalf("Catalog() error = %v", err)
	}
	if len(models) == 0 {
		t.Fatal("curated catalog is empty")
	}
	for _, m := range models {
		if err := ValidateCatalog([]CatalogModel{m}); err != nil {
			t.Fatalf("model %s failed validation: %v", m.Repo, err)
		}
	}
}

func TestValidateCatalogRejectsBadPins(t *testing.T) {
	good := func() CatalogModel {
		return CatalogModel{
			Repo:     "Qwen/Qwen2.5-0.5B-Instruct-GGUF",
			Revision: "9217f5db79a29953eb74d5343926648285ec7e67",
			License:  "Apache-2.0",
			Files:    []CatalogFile{{Name: "model-q4_k_m.gguf", Size: 491400032, SHA256: strings.Repeat("ab", 32)}},
		}
	}
	clone := func(m CatalogModel) CatalogModel {
		m.Files = append([]CatalogFile(nil), m.Files...)
		return m
	}

	// Positive control: an unmodified model must validate.
	if err := ValidateCatalog([]CatalogModel{good()}); err != nil {
		t.Fatalf("positive control rejected: %v", err)
	}

	for _, tc := range []struct {
		name    string
		mutate  func(*CatalogModel)
		wantErr string
	}{
		{"branch revision", func(m *CatalogModel) { m.Revision = "main" }, "revision"},
		{"short revision", func(m *CatalogModel) { m.Revision = strings.Repeat("a", 39) }, "revision"},
		{"missing license", func(m *CatalogModel) { m.License = "" }, "license"},
		{"escape in license", func(m *CatalogModel) { m.License = "Apache-2.0\x1b[31m" }, "license"},
		{"newline in license", func(m *CatalogModel) { m.License = "Apache-2.0\n" }, "license"},
		{"bad repo", func(m *CatalogModel) { m.Repo = "../etc/passwd" }, "repo"},
		{"dotdot repo", func(m *CatalogModel) { m.Repo = "../.." }, "repo"},
		{"no files", func(m *CatalogModel) { m.Files = nil }, "files"},
		{"path in file name", func(m *CatalogModel) { m.Files[0].Name = "../evil.gguf" }, "file name"},
		{"slash in file name", func(m *CatalogModel) { m.Files[0].Name = "sub/model.gguf" }, "file name"},
		{"dotdot file name", func(m *CatalogModel) { m.Files[0].Name = ".." }, "file name"},
		{"zero size", func(m *CatalogModel) { m.Files[0].Size = 0 }, "size"},
		{"bad digest", func(m *CatalogModel) { m.Files[0].SHA256 = strings.Repeat("ab", 31) }, "SHA256"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := clone(good())
			tc.mutate(&bad)
			err := ValidateCatalog([]CatalogModel{bad})
			if err == nil {
				t.Fatal("invalid catalog accepted")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not name %q", err, tc.wantErr)
			}
		})
	}

	t.Run("empty catalog", func(t *testing.T) {
		if err := ValidateCatalog(nil); err == nil {
			t.Fatal("empty catalog accepted")
		}
	})

	t.Run("duplicate repo", func(t *testing.T) {
		err := ValidateCatalog([]CatalogModel{good(), good()})
		if err == nil {
			t.Fatal("duplicate repo accepted")
		}
		if !strings.Contains(err.Error(), "duplicate repo") {
			t.Fatalf("error %q does not name the duplicate repo", err)
		}
	})
}

func TestCatalogModelResolveURL(t *testing.T) {
	m := CatalogModel{Repo: "Qwen/Qwen2.5-0.5B-Instruct-GGUF", Revision: "9217f5db79a29953eb74d5343926648285ec7e67"}
	got, err := m.ResolveURL("qwen2.5-0.5b-instruct-q4_k_m.gguf")
	if err != nil {
		t.Fatalf("ResolveURL() error = %v", err)
	}
	want := "https://huggingface.co/Qwen/Qwen2.5-0.5B-Instruct-GGUF/resolve/9217f5db79a29953eb74d5343926648285ec7e67/qwen2.5-0.5b-instruct-q4_k_m.gguf"
	if got != want {
		t.Fatalf("ResolveURL() = %q, want %q", got, want)
	}
	if _, err := m.ResolveURL("../escape.gguf"); err == nil {
		t.Fatal("path traversal accepted in ResolveURL")
	}
}

func TestCatalogReturnsIndependentCopy(t *testing.T) {
	models, err := Catalog()
	if err != nil {
		t.Fatalf("Catalog() error = %v", err)
	}
	models[0].Repo = "tampered"
	again, err := Catalog()
	if err != nil {
		t.Fatalf("Catalog() error = %v", err)
	}
	if again[0].Repo == "tampered" {
		t.Fatal("Catalog() handed out shared state")
	}
}
