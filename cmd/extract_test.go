package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/extract"
)

func TestExtractPlanIsTheOnlyExemptExtractLeaf(t *testing.T) {
	if !isExtractPlanCommand(extractPlanCmd) {
		t.Fatal("extract plan must skip node startup")
	}
	if isExtractPlanCommand(extractCmd) || isExtractPlanCommand(ragIndexCmd) {
		t.Fatal("the startup exemption must stay scoped to the plan leaf")
	}
}

// The command reports the plan and leaves the tree as it was. PDFs are covered
// in internal/extract, whose test binary can act as the PDF child.
func TestExtractPlanCommandOutput(t *testing.T) {
	root := t.TempDir()
	files := map[string][]byte{
		"notes.txt": []byte("plain"),
		"scan.jpg":  {0xff, 0xd8, 0},
		"blob.bin":  {1, 0, 2},
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(root, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var out bytes.Buffer
	extractPlanCmd.SetOut(&out)
	t.Cleanup(func() { extractPlanCmd.SetOut(nil); extractJSON = false })

	extractJSON = true
	if err := extractPlanCmd.RunE(extractPlanCmd, []string{root}); err != nil {
		t.Fatalf("plan --json: %v", err)
	}
	var rep extract.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("decode %q: %v", out.String(), err)
	}
	if rep.Text.Files != 1 || rep.Unsupported.Files != 1 || rep.OCRPagesEstimate != 1 || rep.Formats[extract.FormatImage].Files != 1 {
		t.Fatalf("report = %+v", rep)
	}

	out.Reset()
	extractJSON = false
	if err := extractPlanCmd.RunE(extractPlanCmd, []string{root}); err != nil {
		t.Fatalf("plan: %v", err)
	}
	for _, want := range []string{"skipped_unsupported: 1", ".bin: 1", "OCR pages (thin PDF pages plus images): 1"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != len(files) {
		t.Fatalf("plan changed the tree: %v %v", entries, err)
	}
}
