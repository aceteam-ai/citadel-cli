// Package doctext extracts plain text from document formats the node-local
// index would otherwise treat as opaque binaries: PDF (text layer only) and
// DOCX. It is a leaf package (stdlib plus a pure-Go PDF reader) with no OCR, no
// subprocess and no network access.
//
// Extraction runs on untrusted files, so every call is bounded: a raw-size cap
// is the caller's job (Limits.MaxFileBytes is enforced here too), the page,
// archive-entry and output sizes are capped, a wall-clock deadline applies, and
// the caller's context is honored. A parser panic is converted to an error.
// The one bound that cannot be enforced from outside a pure-Go parser is the
// memory held while a single compressed stream is inflated; the raw-size cap
// and the deadline limit, but do not eliminate, that exposure.
package doctext

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

// Version is folded into the index content hash of an extracted document, so a
// change to extraction behaviour re-indexes files instead of leaving stale text.
const Version = "1"

// Kind names a supported document format.
type Kind string

const (
	KindPDF  Kind = "pdf"
	KindDOCX Kind = "docx"
)

// Extraction methods recorded per indexed file.
const (
	MethodPDFTextLayer = "pdf_text_layer"
	MethodDOCXXML      = "docx_xml"
)

// Default bounds. Callers may tighten them through Limits.
const (
	DefaultMaxFileBytes = 32 << 20 // raw document size
	DefaultMaxTextBytes = 1 << 20  // extracted text kept
	DefaultMaxPages     = 2000
	DefaultTimeout      = 30 * time.Second

	maxDocxEntryBytes = 16 << 20 // inflated word/document.xml
	maxDocxEntries    = 10000
)

// ErrNoText reports a well-formed document that holds no extractable text, such
// as a PDF made of page images. It is a distinct outcome, not a failure.
var ErrNoText = errors.New("document has no extractable text")

// ErrTooLarge reports a document above Limits.MaxFileBytes.
var ErrTooLarge = errors.New("document exceeds the extraction size limit")

// Limits bounds one extraction. A zero field takes its default.
type Limits struct {
	MaxFileBytes int64
	MaxTextBytes int
	MaxPages     int
	Timeout      time.Duration
}

func (l Limits) withDefaults() Limits {
	if l.MaxFileBytes <= 0 {
		l.MaxFileBytes = DefaultMaxFileBytes
	}
	if l.MaxTextBytes <= 0 {
		l.MaxTextBytes = DefaultMaxTextBytes
	}
	if l.MaxPages <= 0 {
		l.MaxPages = DefaultMaxPages
	}
	if l.Timeout <= 0 {
		l.Timeout = DefaultTimeout
	}
	return l
}

// Result is the outcome of a successful extraction.
type Result struct {
	Text   string
	Method string
	// Truncated is true when the text hit MaxTextBytes or MaxPages and the tail
	// was dropped.
	Truncated bool
}

// KindOf classifies a path by its extension (case-insensitive). The empty Kind
// means the file is not a supported document.
func KindOf(path string) Kind {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".pdf":
		return KindPDF
	case ".docx":
		return KindDOCX
	}
	return ""
}

// Extract returns the text of the document at path. It returns ErrNoText for a
// document with no text, ErrTooLarge above the size cap, ctx.Err() on
// cancellation, and a descriptive error for a malformed document.
func Extract(ctx context.Context, path string, kind Kind, lim Limits) (Result, error) {
	lim = lim.withDefaults()
	f, err := os.Open(path)
	if err != nil {
		return Result{}, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return Result{}, err
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return Result{}, errors.New("not a regular file")
	}
	if st.Size() > lim.MaxFileBytes {
		f.Close()
		return Result{}, ErrTooLarge
	}

	ctx, cancel := context.WithTimeout(ctx, lim.Timeout)
	defer cancel()

	type outcome struct {
		res Result
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		var o outcome
		// The goroutine owns the descriptor: on a timeout the caller returns
		// while a stuck parser may still be reading it.
		defer f.Close()
		defer func() {
			if r := recover(); r != nil {
				o = outcome{err: fmt.Errorf("malformed document: %v", r)}
			}
			done <- o
		}()
		switch kind {
		case KindPDF:
			o.res, o.err = extractPDF(ctx, f, st.Size(), lim)
		case KindDOCX:
			o.res, o.err = extractDOCX(ctx, f, st.Size(), lim)
		default:
			o.err = fmt.Errorf("unsupported document kind %q", kind)
		}
	}()

	// The extractor checks ctx between pages and elements, but a parser stuck in
	// one object cannot be interrupted; returning here lets the worker move on.
	select {
	case o := <-done:
		if o.err != nil {
			return Result{}, o.err
		}
		res := o.res
		res.Text = cleanText(res.Text)
		if !hasContent(res.Text) {
			return Result{}, ErrNoText
		}
		return res, nil
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
}

// cleanText makes extracted text safe to chunk and embed: valid UTF-8, no NULs
// or other control characters except newline and tab, and no runs of blank
// lines longer than one.
func cleanText(s string) string {
	s = strings.ToValidUTF8(s, "")
	var b strings.Builder
	b.Grow(len(s))
	nl := 0
	for _, r := range s {
		switch {
		case r == '\r':
			continue
		case r == '\n':
			nl++
			if nl > 2 {
				continue
			}
			b.WriteByte('\n')
			continue
		case r == '\t':
		case unicode.IsControl(r):
			continue
		}
		nl = 0
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// hasContent reports whether s holds at least one letter or digit, so a PDF of
// only whitespace or glyph-less operators counts as having no text.
func hasContent(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}
