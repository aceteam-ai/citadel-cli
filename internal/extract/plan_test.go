package extract

import (
	"context"
	"crypto/sha256"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/doctext"
	"github.com/aceteam-ai/citadel-cli/internal/doctext/doctexttest"
)

// TestMain lets the test binary act as the doctext PDF child.
func TestMain(m *testing.M) {
	doctext.RunChildIfRequested()
	os.Exit(m.Run())
}

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// snapshot records every path under root with its mode and content hash, so a
// test can prove Plan wrote, removed and changed nothing.
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		v := info.Mode().String() + " " + info.ModTime().String()
		if info.Mode().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(b)
			v += " " + string(sum[:])
		}
		out[p] = v
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func binary(tag string) []byte { return append([]byte(tag), 0, 1, 2, 3) }

func buildFixtureTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	cover := strings.Repeat("Recorded ", 20)
	// A typed cover sheet over three scanned pages: the per-page rule must OCR
	// pages 2 to 4 even though the file as a whole clears the threshold.
	write(t, filepath.Join(root, "scans", "deed.pdf"), doctexttest.MixedPDF(cover, "", "", ""))
	write(t, filepath.Join(root, "digital.pdf"), doctexttest.PDF(cover, cover))
	write(t, filepath.Join(root, "old", "letter.doc"), binary("doc"))
	write(t, filepath.Join(root, "report.DOCX"), doctexttest.DOCX("hello"))
	write(t, filepath.Join(root, "sheets", "a.xls"), binary("xls"))
	write(t, filepath.Join(root, "sheets", "b.xlsx"), binary("xlsx"))
	write(t, filepath.Join(root, "flyer.pub"), binary("pub"))
	write(t, filepath.Join(root, "memo.wps"), binary("wps"))
	write(t, filepath.Join(root, "mail", "m.msg"), binary("msg"))
	write(t, filepath.Join(root, "mail", "box.pst"), binary("pst"))
	write(t, filepath.Join(root, "photo.jpg"), binary("jpg"))
	write(t, filepath.Join(root, "photo2.JPEG"), binary("jpeg"))
	write(t, filepath.Join(root, "notes.txt"), []byte("plain notes"))
	write(t, filepath.Join(root, "blob.bin"), binary("bin"))
	write(t, filepath.Join(root, "noext"), binary("x"))
	write(t, filepath.Join(root, "node_modules", "dep.pdf"), doctexttest.ImagePDF())
	if runtime.GOOS != "windows" {
		if err := os.Symlink(filepath.Join(root, "digital.pdf"), filepath.Join(root, "link.pdf")); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestPlanFixtureTree(t *testing.T) {
	root := buildFixtureTree(t)
	before := snapshot(t, root)

	rep, err := Plan(context.Background(), root, PlanOptions{})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if after := snapshot(t, root); !reflect.DeepEqual(before, after) {
		t.Fatal("Plan changed the tree; it must write nothing")
	}

	wantFormats := map[Format]int{
		FormatPDF: 2, FormatDOC: 1, FormatDOCX: 1, FormatXLS: 1, FormatXLSX: 1,
		FormatPUB: 1, FormatWPS: 1, FormatMSG: 1, FormatPST: 1, FormatImage: 2,
	}
	got := map[Format]int{}
	for f, c := range rep.Formats {
		got[f] = c.Files
	}
	if !reflect.DeepEqual(got, wantFormats) {
		t.Errorf("formats = %v, want %v", got, wantFormats)
	}
	if rep.Text.Files != 1 {
		t.Errorf("text files = %d, want 1", rep.Text.Files)
	}
	if rep.Unsupported.Files != 2 || rep.Unsupported.ByExtension[".bin"] != 1 || rep.Unsupported.ByExtension["(none)"] != 1 {
		t.Errorf("skipped_unsupported = %+v, want .bin and (none)", rep.Unsupported)
	}
	wantPDF := PDFPlan{Files: 2, Pages: 6, OCRPages: 3, FilesWithOCRPages: 1, FullyDigital: 1}
	if rep.PDF != wantPDF {
		t.Errorf("pdf = %+v, want %+v", rep.PDF, wantPDF)
	}
	if rep.OCRPagesEstimate != 5 { // three thin pages plus two images
		t.Errorf("ocr_pages_estimate = %d, want 5", rep.OCRPagesEstimate)
	}
	if rep.Files != 15 {
		t.Errorf("files = %d, want 15", rep.Files)
	}
	if rep.Skipped.NoiseDirs != 1 {
		t.Errorf("noise dirs = %d, want 1", rep.Skipped.NoiseDirs)
	}
	if runtime.GOOS != "windows" && rep.Skipped.Symlinks != 1 {
		t.Errorf("symlinks = %d, want 1", rep.Skipped.Symlinks)
	}
}

func TestPlanSingleFileAndDigitalPDF(t *testing.T) {
	p := filepath.Join(t.TempDir(), "digital.pdf")
	write(t, p, doctexttest.PDF(strings.Repeat("x", 150)))
	rep, err := Plan(context.Background(), p, PlanOptions{})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if rep.PDF.OCRPages != 0 || rep.PDF.FullyDigital != 1 || rep.OCRPagesEstimate != 0 {
		t.Fatalf("pdf = %+v estimate %d, want no OCR pages", rep.PDF, rep.OCRPagesEstimate)
	}
}

func TestPlanCountsUnmeasuredPDFWithoutFailing(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "bad.pdf"), []byte("not a pdf"))
	write(t, filepath.Join(root, "ok.pdf"), doctexttest.ImagePDF())
	rep, err := Plan(context.Background(), root, PlanOptions{})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if rep.PDF.Unmeasured != 1 || rep.PDF.OCRPages != 1 {
		t.Fatalf("pdf = %+v, want one unmeasured and one OCR page", rep.PDF)
	}
}

func TestPlanStopsOnCancel(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a.pdf"), doctexttest.PDF("a"))
	write(t, filepath.Join(root, "b.pdf"), doctexttest.PDF("b"))
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	_, err := Plan(ctx, root, PlanOptions{PDFPageChars: func(ctx context.Context, _ string, _ doctext.Limits) (doctext.PageStats, error) {
		calls++
		cancel()
		return doctext.PageStats{}, ctx.Err()
	}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if calls != 1 {
		t.Fatalf("measured %d PDFs after cancel, want 1", calls)
	}
}

func TestPlanMissingRoot(t *testing.T) {
	if _, err := Plan(context.Background(), filepath.Join(t.TempDir(), "absent"), PlanOptions{}); err == nil {
		t.Fatal("Plan on a missing root succeeded")
	}
}
