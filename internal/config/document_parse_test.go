package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/engine"
)

func TestLoadDocumentParseMissingFileIsNoDefault(t *testing.T) {
	d, err := LoadDocumentParse(t.TempDir())
	if err != nil || d == nil || d.Default != "" || d.Model != "" {
		t.Fatalf("got %+v, %v", d, err)
	}
}

func TestDocumentParseRoundTripNormalizesModel(t *testing.T) {
	dir := t.TempDir()
	if err := SaveDocumentParse(dir, &DocumentParse{Default: "granite-docling", Model: "500M"}); err != nil {
		t.Fatal(err)
	}
	got, err := LoadDocumentParse(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Default != "granite-docling" || got.Model != engine.GraniteDoclingModel500M {
		t.Fatalf("got %+v", got)
	}
}

func TestSaveDocumentParseRefusesInvalidAndKeepsTheOldFile(t *testing.T) {
	dir := t.TempDir()
	if err := SaveDocumentParse(dir, &DocumentParse{Default: "unlimited-ocr"}); err != nil {
		t.Fatal(err)
	}
	bad := []*DocumentParse{
		{Default: "vllm"},                              // a chat engine
		{Default: "no-such-engine"},                    //
		{Default: "unlimited-ocr", Model: "2b"},        // no allowlist: not selectable
		{Default: "granite-docling", Model: "70b"},     // not allowed
		{Model: "2b"},                                  // model without an engine
		{Default: "granite-docling", Model: "../../x"}, //
	}
	for _, d := range bad {
		if err := SaveDocumentParse(dir, d); err == nil {
			t.Errorf("SaveDocumentParse(%+v) = nil, want an error", d)
		}
	}
	got, err := LoadDocumentParse(dir)
	if err != nil || got.Default != "unlimited-ocr" {
		t.Fatalf("old file lost: %+v, %v", got, err)
	}
}

// A damaged file is an error, never the default: the caller must not route a
// request to a parser the operator did not choose.
func TestLoadDocumentParseIsStrict(t *testing.T) {
	cases := map[string]string{
		"unparseable":  "default: [",
		"unknown key":  "default: unlimited-ocr\ndeafult: x\n",
		"not a parser": "default: vllm\n",
		"bad model":    "default: granite-docling\nmodel: huge\n",
		"model no eng": "model: 2b\n",
		"wrong type":   "default: 7\nmodel: [a]\n",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, documentParseFile), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			d, err := LoadDocumentParse(dir)
			if err == nil || d != nil {
				t.Fatalf("got %+v, %v; want an error and no result", d, err)
			}
		})
	}
}

func TestLoadDocumentParseUnreadableIsAnError(t *testing.T) {
	dir := t.TempDir()
	// A directory where the file should be: readable as a path, not as a file.
	if err := os.Mkdir(filepath.Join(dir, documentParseFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if d, err := LoadDocumentParse(dir); err == nil || d != nil {
		t.Fatalf("got %+v, %v", d, err)
	}
}

// The save is a rename, so no temp file survives a successful or a failed save.
func TestSaveDocumentParseLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	_ = SaveDocumentParse(dir, &DocumentParse{Default: "granite-docling", Model: "2b"})
	_ = SaveDocumentParse(dir, &DocumentParse{Default: "nope"})
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("leftover %s", e.Name())
		}
	}
	if len(entries) != 1 {
		t.Errorf("entries = %v", entries)
	}
}

// A save keeps the existing file's owner through the same helper SavePermissions
// uses; the helper itself is covered by ownerDecision's tests.
func TestSaveDocumentParseKeepsTheExistingOwner(t *testing.T) {
	dir := t.TempDir()
	var gotExisting string
	old := documentParseKeepOwner
	documentParseKeepOwner = func(tmp *os.File, existing string) error {
		gotExisting = existing
		return nil
	}
	t.Cleanup(func() { documentParseKeepOwner = old })
	if err := SaveDocumentParse(dir, &DocumentParse{Default: "unlimited-ocr"}); err != nil {
		t.Fatal(err)
	}
	if gotExisting != filepath.Join(dir, documentParseFile) {
		t.Fatalf("keepOwner called with %q", gotExisting)
	}
	// A refusal to keep the owner refuses the save and leaves the old file.
	documentParseKeepOwner = func(*os.File, string) error { return errors.New("cannot keep owner") }
	if err := SaveDocumentParse(dir, &DocumentParse{Default: "granite-docling"}); err == nil {
		t.Fatal("save succeeded although the owner could not be kept")
	}
	if got, _ := LoadDocumentParse(dir); got == nil || got.Default != "unlimited-ocr" {
		t.Fatalf("old file lost: %+v", got)
	}
}
