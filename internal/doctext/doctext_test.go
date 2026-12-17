package doctext

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/doctext/doctexttest"
)

// TestMain lets the test binary act as the extraction child (the default child
// command re-executes os.Executable) and as the fake children in child_test.go.
func TestMain(m *testing.M) {
	if mode := os.Getenv("DOCTEXT_FAKE_CHILD"); mode != "" {
		os.Exit(fakeChild(mode))
	}
	RunChildIfRequested()
	os.Exit(m.Run())
}

func write(t *testing.T, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestKindOf(t *testing.T) {
	for path, want := range map[string]Kind{
		"a.pdf": KindPDF, "B.PDF": KindPDF, "c.docx": KindDOCX, "d.md": "", "e": "", "f.doc": "",
	} {
		if got := KindOf(path); got != want {
			t.Errorf("KindOf(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestExtractPDFTextLayer(t *testing.T) {
	p := write(t, "a.pdf", doctexttest.PDF("Quarterly revenue grew twelve percent", "Second page about kittens"))
	res, err := Extract(context.Background(), p, KindPDF, Limits{})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if res.Method != MethodPDFTextLayer {
		t.Errorf("method = %q", res.Method)
	}
	for _, want := range []string{"Quarterly revenue grew twelve percent", "Second page about kittens"} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("text %q missing %q", res.Text, want)
		}
	}
}

func TestExtractPDFWithoutTextLayerIsNoText(t *testing.T) {
	p := write(t, "scan.pdf", doctexttest.ImagePDF())
	if _, err := Extract(context.Background(), p, KindPDF, Limits{}); !errors.Is(err, ErrNoText) {
		t.Fatalf("err = %v, want ErrNoText", err)
	}
}

func TestExtractCorruptPDFFailsWithoutPanic(t *testing.T) {
	good := doctexttest.PDF("some text here")
	cases := map[string][]byte{
		"garbage":   []byte("not a pdf at all, just words"),
		"truncated": good[:len(good)/2],
		"header":    []byte("%PDF-1.7\n"),
		"empty":     {},
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			p := write(t, name+".pdf", data)
			_, err := Extract(context.Background(), p, KindPDF, Limits{})
			if !errors.Is(err, ErrMalformed) {
				t.Fatalf("err = %v, want ErrMalformed", err)
			}
		})
	}
}

func TestExtractPDFTextCapIsEnforcedByTheChild(t *testing.T) {
	p := write(t, "long.pdf", doctexttest.PDF(strings.Repeat("word ", 100)))
	res, err := Extract(context.Background(), p, KindPDF, Limits{MaxTextBytes: 50})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated || len(res.Text) > 50 {
		t.Fatalf("truncated=%v len=%d", res.Truncated, len(res.Text))
	}
}

func TestExtractPageCap(t *testing.T) {
	p := write(t, "a.pdf", doctexttest.PDF("alpha page", "beta page", "gamma page"))
	res, err := Extract(context.Background(), p, KindPDF, Limits{MaxPages: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated || strings.Contains(res.Text, "beta") {
		t.Fatalf("truncated=%v text=%q", res.Truncated, res.Text)
	}
}

func TestExtractSizeCap(t *testing.T) {
	p := write(t, "a.pdf", doctexttest.PDF("hello world"))
	if _, err := Extract(context.Background(), p, KindPDF, Limits{MaxFileBytes: 10}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
}

func TestLimitsClampTheRawCap(t *testing.T) {
	if got := (Limits{MaxFileBytes: 1 << 40}).withDefaults().MaxFileBytes; got != MaxFileBytesCeiling {
		t.Fatalf("MaxFileBytes = %d, want the ceiling %d", got, MaxFileBytesCeiling)
	}
}

func TestExtractHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for name, tc := range map[string]struct {
		kind Kind
		data []byte
	}{
		"pdf":  {KindPDF, doctexttest.PDF("hello world")},
		"docx": {KindDOCX, doctexttest.DOCX("hello world")},
	} {
		p := write(t, "a."+name, tc.data)
		if _, err := Extract(ctx, p, tc.kind, Limits{}); !errors.Is(err, context.Canceled) {
			t.Errorf("%s: err = %v, want context.Canceled", name, err)
		}
	}
}

// ---- DOCX ----

func TestExtractDOCX(t *testing.T) {
	p := write(t, "a.docx", doctexttest.DOCX("First paragraph about cats.", "Second paragraph about databases."))
	res, err := Extract(context.Background(), p, KindDOCX, Limits{})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if res.Method != MethodDOCXXML {
		t.Errorf("method = %q", res.Method)
	}
	if !strings.Contains(res.Text, "First paragraph about cats.\n\nSecond paragraph about databases.") {
		t.Errorf("paragraphs not separated: %q", res.Text)
	}
}

func TestExtractEmptyDOCXIsNoText(t *testing.T) {
	p := write(t, "e.docx", doctexttest.DOCX("   "))
	if _, err := Extract(context.Background(), p, KindDOCX, Limits{}); !errors.Is(err, ErrNoText) {
		t.Fatalf("err = %v, want ErrNoText", err)
	}
}

func TestExtractBadDOCX(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("other.xml")
	_, _ = w.Write([]byte("<x/>"))
	_ = zw.Close()
	for name, data := range map[string][]byte{
		"not-a-zip":   []byte("plain text"),
		"no-document": buf.Bytes(),
	} {
		p := write(t, name+".docx", data)
		if _, err := Extract(context.Background(), p, KindDOCX, Limits{}); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: err = %v, want ErrMalformed", name, err)
		}
	}
}

func TestAppendCappedIsTheOutputCap(t *testing.T) {
	var b strings.Builder
	if !appendCapped(&b, strings.Repeat("a", 50), 10) || b.Len() != 10 {
		t.Fatalf("len=%d, want 10 and truncated", b.Len())
	}
	if !appendCapped(&b, "more", 10) || b.Len() != 10 {
		t.Fatalf("a full builder must stay full")
	}
}

func TestExtractDOCXTextCap(t *testing.T) {
	p := write(t, "a.docx", doctexttest.DOCX(strings.Repeat("word ", 200)))
	res, err := Extract(context.Background(), p, KindDOCX, Limits{MaxTextBytes: 100})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated || len(res.Text) > 100 {
		t.Fatalf("truncated=%v len=%d", res.Truncated, len(res.Text))
	}
}

func TestExtractDOCXParserPanicIsMalformed(t *testing.T) {
	old := extractDOCXFn
	extractDOCXFn = func(context.Context, io.ReaderAt, int64, Limits) (Result, error) { panic("boom") }
	defer func() { extractDOCXFn = old }()
	p := write(t, "a.docx", doctexttest.DOCX("hello"))
	if _, err := Extract(context.Background(), p, KindDOCX, Limits{}); !errors.Is(err, ErrMalformed) {
		t.Fatalf("err = %v, want ErrMalformed", err)
	}
}

// docxWith builds a DOCX whose word/document.xml is prefix + repeat*n + suffix,
// plus extra empty entries.
func docxWith(t *testing.T, prefix, repeat string, n int, suffix string, extra int) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte(prefix))
	chunk := strings.Repeat(repeat, 1000)
	for i := 0; i < n/1000; i++ {
		_, _ = w.Write([]byte(chunk))
	}
	_, _ = w.Write([]byte(suffix))
	for i := 0; i < extra; i++ {
		if _, err := zw.Create(fmt.Sprintf("e%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

const docxOpen = `<w:document xmlns:w="x"><w:body>`
const docxClose = `</w:body></w:document>`

func TestExtractDOCXInflatedEntryCap(t *testing.T) {
	// Non-text markup well past maxDocxEntryBytes: only the inflate cap stops it,
	// so the document must be reported malformed, not read to the end.
	data := docxWith(t, docxOpen, "<w:x/>", maxDocxEntryBytes*2/6, docxClose, 0)
	p := write(t, "bomb.docx", data)
	if _, err := Extract(context.Background(), p, KindDOCX, Limits{}); !errors.Is(err, ErrMalformed) {
		t.Fatalf("err = %v, want ErrMalformed from the inflate cap", err)
	}
}

func TestExtractDOCXEntryCountCap(t *testing.T) {
	p := write(t, "many.docx", docxWith(t, docxOpen+`<w:p><w:r><w:t>hi</w:t></w:r></w:p>`, "", 0, docxClose, maxDocxEntries+1))
	if _, err := Extract(context.Background(), p, KindDOCX, Limits{}); !errors.Is(err, ErrMalformed) {
		t.Fatalf("err = %v, want ErrMalformed from the entry cap", err)
	}
	ok := write(t, "few.docx", docxWith(t, docxOpen+`<w:p><w:r><w:t>hi there</w:t></w:r></w:p>`, "", 0, docxClose, 50))
	if _, err := Extract(context.Background(), ok, KindDOCX, Limits{}); err != nil {
		t.Fatalf("a normal archive must pass: %v", err)
	}
}

func TestExtractDOCXNestingCap(t *testing.T) {
	n := maxDocxDepth + 10
	deep := write(t, "deep.docx", docxWith(t, docxOpen+strings.Repeat("<w:a>", n)+strings.Repeat("</w:a>", n), "", 0, docxClose, 0))
	if _, err := Extract(context.Background(), deep, KindDOCX, Limits{}); !errors.Is(err, ErrMalformed) {
		t.Fatalf("err = %v, want ErrMalformed from the nesting cap", err)
	}
}
