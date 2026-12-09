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
	good := CatalogModel{
		Repo:     "Qwen/Qwen2.5-0.5B-Instruct-GGUF",
		Revision: "9217f5db79a29953eb74d5343926648285ec7e67",
		License:  "Apache-2.0",
		Files:    []CatalogFile{{Name: "model-q4_k_m.gguf", Size: 491400032, SHA256: strings.Repeat("ab", 32)}},
	}
	for _, tc := range []struct {
		name   string
		mutate func(*CatalogModel)
	}{
		{"empty catalog", nil},
		{"branch revision", func(m *CatalogModel) { m.Revision = "main" }},
		{"short revision", func(m *CatalogModel) { m.Revision = strings.Repeat("a", 39) }},
		{"missing license", func(m *CatalogModel) { m.License = "" }},
		{"bad repo", func(m *CatalogModel) { m.Repo = "../etc/passwd" }},
		{"no files", func(m *CatalogModel) { m.Files = nil }},
		{"path in file name", func(m *CatalogModel) { m.Files[0].Name = "../evil.gguf" }},
		{"slash in file name", func(m *CatalogModel) { m.Files[0].Name = "sub/model.gguf" }},
		{"zero size", func(m *CatalogModel) { m.Files[0].Size = 0 }},
		{"bad digest", func(m *CatalogModel) { m.Files[0].SHA256 = strings.Repeat("ab", 31) }},
		{"duplicate repo", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			switch tc.name {
			case "empty catalog":
				if err := ValidateCatalog(nil); err == nil {
					t.Fatal("empty catalog accepted")
				}
				return
			case "duplicate repo":
				dup := good
				if err := ValidateCatalog([]CatalogModel{good, dup}); err == nil {
					t.Fatal("duplicate repo accepted")
				}
				return
			}
			bad := good
			tc.mutate(&bad)
			if err := ValidateCatalog([]CatalogModel{bad}); err == nil {
				t.Fatal("invalid catalog accepted")
			}
		})
	}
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
