package doctext

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/doctext/doctexttest"
)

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
			if err == nil {
				t.Fatal("expected an error")
			}
			if errors.Is(err, ErrNoText) {
				t.Fatalf("a corrupt file must be a failure, not no-text: %v", err)
			}
		})
	}
}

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
		if _, err := Extract(context.Background(), p, KindDOCX, Limits{}); err == nil || errors.Is(err, ErrNoText) {
			t.Errorf("%s: err = %v, want a malformed-document failure", name, err)
		}
	}
}

func TestExtractSizeCap(t *testing.T) {
	p := write(t, "a.pdf", doctexttest.PDF("hello world"))
	if _, err := Extract(context.Background(), p, KindPDF, Limits{MaxFileBytes: 10}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
}

func TestExtractTextCapTruncates(t *testing.T) {
	p := write(t, "a.docx", doctexttest.DOCX(strings.Repeat("word ", 200)))
	res, err := Extract(context.Background(), p, KindDOCX, Limits{MaxTextBytes: 100})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated || len(res.Text) > 100 {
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

func TestExtractHonorsCancellation(t *testing.T) {
	p := write(t, "a.pdf", doctexttest.PDF("hello world"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	_, err := Extract(ctx, p, KindPDF, Limits{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("cancellation was not prompt")
	}
}

func TestExtractZipBombEntryIsBounded(t *testing.T) {
	// word/document.xml inflates far past the entry cap; the read must stop at
	// the cap and the document be reported as malformed or truncated, never read
	// to the end.
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("word/document.xml")
	_, _ = w.Write([]byte(`<w:document xmlns:w="x"><w:body><w:p><w:r><w:t>`))
	chunk := bytes.Repeat([]byte("a"), 1<<20)
	for i := 0; i < maxDocxEntryBytes>>20+8; i++ {
		_, _ = w.Write(chunk)
	}
	_ = zw.Close()
	p := write(t, "bomb.docx", buf.Bytes())
	res, err := Extract(context.Background(), p, KindDOCX, Limits{})
	if err == nil && len(res.Text) > DefaultMaxTextBytes {
		t.Fatalf("text not bounded: %d bytes", len(res.Text))
	}
}

func TestCleanText(t *testing.T) {
	got := cleanText("a\x00b\r\n\n\n\n\nc\x07\td\xff")
	if got != "ab\n\nc\td" {
		t.Fatalf("cleanText = %q", got)
	}
}
