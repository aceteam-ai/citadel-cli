package bench

import (
	"bytes"
	"flag"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

var updateSample = flag.Bool("update-sample", false, "rewrite the committed sample set")

// TestSampleSetIsUpToDate pins the committed sample pages and ground truth to
// the generator. PNGs are compared by decoded pixels, not bytes, so a change in
// the standard library's compressor does not fail it.
func TestSampleSetIsUpToDate(t *testing.T) {
	if *updateSample {
		if err := GenerateSample("sample"); err != nil {
			t.Fatal(err)
		}
		return
	}
	gen := t.TempDir()
	if err := GenerateSample(gen); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(gen)
	if err != nil {
		t.Fatal(err)
	}
	committed, err := sampleFS.ReadDir("sample")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(committed) {
		t.Fatalf("generator makes %d files, %d are committed (run with -update-sample)", len(entries), len(committed))
	}
	for _, e := range entries {
		want, err := os.ReadFile(filepath.Join(gen, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		got, err := sampleFS.ReadFile("sample/" + e.Name())
		if err != nil {
			t.Fatalf("%s is not committed (run with -update-sample)", e.Name())
		}
		if filepath.Ext(e.Name()) == ".md" {
			if !bytes.Equal(got, want) {
				t.Errorf("%s differs from the generator (run with -update-sample)", e.Name())
			}
			continue
		}
		if !samePixels(t, got, want) {
			t.Errorf("%s differs from the generator (run with -update-sample)", e.Name())
		}
	}
}

func samePixels(t *testing.T, a, b []byte) bool {
	t.Helper()
	ia, err := png.Decode(bytes.NewReader(a))
	if err != nil {
		t.Fatal(err)
	}
	ib, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if ia.Bounds() != ib.Bounds() {
		return false
	}
	ga, gb := ia.(*image.Gray), ib.(*image.Gray)
	return bytes.Equal(ga.Pix, gb.Pix)
}

// TestSampleSetShape: the set loads, every page has ground truth, at least one
// page has a table and at least one does not.
func TestSampleSetShape(t *testing.T) {
	dir := t.TempDir()
	if err := WriteSample(dir); err != nil {
		t.Fatal(err)
	}
	set, err := LoadPageSet(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Pages) < 4 {
		t.Fatalf("want at least 4 sample pages, got %d", len(set.Pages))
	}
	tables, plain := 0, 0
	for _, p := range set.Pages {
		if !p.HasGroundTruth {
			t.Errorf("%s has no ground truth", p.Name)
		}
		if MarkdownHasTable(p.GroundTruth) {
			tables++
		} else {
			plain++
		}
	}
	if tables == 0 || plain == 0 {
		t.Errorf("sample needs pages with and without a table, got %d with, %d without", tables, plain)
	}
}
