package doctext

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/doctext/doctexttest"
)

func writePDF(t *testing.T, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "doc.pdf")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// A typed cover page followed by scanned pages: each page is measured on its
// own, so the scanned pages report zero even though page 1 has text.
func TestPDFPageCharsMeasuresEachPage(t *testing.T) {
	cover := strings.Repeat("Recorded ", 20)
	p := writePDF(t, doctexttest.MixedPDF(cover, "", "", ""))
	ps, err := PDFPageChars(context.Background(), p, Limits{})
	if err != nil {
		t.Fatalf("PDFPageChars: %v", err)
	}
	if len(ps.Chars) != 4 || ps.Truncated {
		t.Fatalf("got %+v, want four untruncated pages", ps)
	}
	if ps.Chars[0] != NonSpaceRunes(cover) {
		t.Errorf("page 1 chars = %d, want %d", ps.Chars[0], NonSpaceRunes(cover))
	}
	if !reflect.DeepEqual(ps.Chars[1:], []int{0, 0, 0}) {
		t.Errorf("scanned pages = %v, want zeros", ps.Chars[1:])
	}
}

func TestPDFPageChars_ImageOnlyIsNotAnError(t *testing.T) {
	p := writePDF(t, doctexttest.ImagePDF())
	ps, err := PDFPageChars(context.Background(), p, Limits{})
	if err != nil {
		t.Fatalf("PDFPageChars: %v", err)
	}
	if !reflect.DeepEqual(ps.Chars, []int{0}) {
		t.Fatalf("chars = %v, want [0]", ps.Chars)
	}
}

func TestPDFPageChars_TruncatesAtMaxPages(t *testing.T) {
	p := writePDF(t, doctexttest.PDF("one", "two", "three"))
	ps, err := PDFPageChars(context.Background(), p, Limits{MaxPages: 2})
	if err != nil {
		t.Fatalf("PDFPageChars: %v", err)
	}
	if !ps.Truncated || !reflect.DeepEqual(ps.Chars, []int{3, 3}) {
		t.Fatalf("got %+v, want two pages, truncated", ps)
	}
}

func TestPDFPageChars_Malformed(t *testing.T) {
	p := writePDF(t, []byte("not a pdf at all"))
	if _, err := PDFPageChars(context.Background(), p, Limits{}); !errors.Is(err, ErrMalformed) {
		t.Fatalf("err = %v, want ErrMalformed", err)
	}
}

func TestPDFPageChars_TooLarge(t *testing.T) {
	p := writePDF(t, doctexttest.PDF("hello"))
	if _, err := PDFPageChars(context.Background(), p, Limits{MaxFileBytes: 10}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
}

func TestPageStatsRoundTrip(t *testing.T) {
	in := PageStats{Chars: []int{0, 12, UnreadablePage, 400}, Truncated: true}
	out, err := decodePageStats(encodePageStats(in))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("round trip = %+v, want %+v", out, in)
	}
	for _, bad := range []string{"0", "0x", "0-2", "01,,2"} {
		if _, err := decodePageStats([]byte(bad)); err == nil {
			t.Errorf("decodePageStats(%q) accepted bad input", bad)
		}
	}
}
