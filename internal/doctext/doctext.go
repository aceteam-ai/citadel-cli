// Package doctext extracts plain text from document formats the node-local
// index would otherwise treat as opaque binaries: PDF (text layer only) and
// DOCX. It does no OCR and no network access.
//
// Extraction runs on untrusted files, so every call is bounded.
//
// PDF is parsed in a child process (see child.go): the pure-Go parser has no
// limit on inflated stream or token size, so a few KiB of input can reach
// gigabytes of heap, and a Go out-of-memory is a fatal error that no recover
// can catch. The parent owns the wall-clock deadline (it kills the child and
// its process group, or its job object on Windows), a stdout cap, and a
// one-child-at-a-time semaphore held until the child is reaped. The child owns
// its memory ceiling (see child_limits.go for what each OS enforces).
//
// DOCX is parsed in-process, bounded by an entry-count check before the archive
// index is built, an inflated-size cap on word/document.xml, an XML nesting
// cap, the output cap and periodic cancellation checks; a parser panic becomes
// ErrMalformed.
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
// change to extraction behaviour re-indexes files instead of leaving stale text,
// and it ties a remembered outcome to the extractor that produced it. Bump it
// whenever extraction logic or limits change.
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
	// MaxFileBytesCeiling is the largest raw size any caller can request.
	MaxFileBytesCeiling = 128 << 20
	DefaultMaxTextBytes = 1 << 20 // extracted text kept
	DefaultMaxPages     = 2000
	DefaultTimeout      = 30 * time.Second

	maxDocxEntryBytes = 16 << 20 // inflated word/document.xml
	maxDocxEntries    = 10000
	maxDocxDepth      = 256 // XML element nesting
)

// ErrNoText reports a well-formed document that holds no extractable text, such
// as a PDF made of page images. It is a distinct outcome, not a failure.
var ErrNoText = errors.New("document has no extractable text")

// ErrTooLarge reports a document above Limits.MaxFileBytes.
var ErrTooLarge = errors.New("document exceeds the extraction size limit")

// ErrMalformed reports a document the parser rejected, including a parser panic.
var ErrMalformed = errors.New("malformed document")

// ErrExtractorFailed reports an extraction child that crashed, was killed, hit
// its memory ceiling or overflowed its output cap.
var ErrExtractorFailed = errors.New("document extractor failed or exceeded its limits")

// ErrMemoryCeiling reports an extraction child that hit its own memory ceiling.
// It is an ErrExtractorFailed and, unlike the other extractor failures, a
// property of the file.
var ErrMemoryCeiling = fmt.Errorf("%w: memory ceiling exceeded", ErrExtractorFailed)

// ErrTimeout reports an extraction that hit Limits.Timeout.
var ErrTimeout = errors.New("document extraction timed out")

// ErrUnavailable reports that extraction could not be attempted at all (for
// example the extractor binary could not be started). It says nothing about the
// document, so callers must not remember it as a property of the file.
var ErrUnavailable = errors.New("document extractor unavailable")

// Remember reports whether err is a deterministic property of the file, so a
// caller may remember it against the file's content hash and skip the file until
// its bytes (or the extractor version) change. Only a child that ran to
// completion and rejected the file, a document with no text, and the child's
// own memory-ceiling exit qualify. Everything that can come from the machine
// instead (a timeout, a signal death such as the kernel OOM killer, an unknown
// exit code, a child that could not start or ran a different binary, an output
// overflow, or the caller's cancellation) is transient and never remembered.
func Remember(err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, ErrNoText), errors.Is(err, ErrMalformed), errors.Is(err, ErrMemoryCeiling):
		return true
	}
	return false
}

// Limits bounds one extraction. A zero field takes its default.
type Limits struct {
	MaxFileBytes int64
	MaxTextBytes int
	MaxPages     int
	Timeout      time.Duration

	// pageStats selects the child's page-statistics mode (PDFPageChars).
	pageStats bool
}

func (l Limits) withDefaults() Limits {
	if l.MaxFileBytes <= 0 {
		l.MaxFileBytes = DefaultMaxFileBytes
	}
	if l.MaxFileBytes > MaxFileBytesCeiling {
		l.MaxFileBytes = MaxFileBytesCeiling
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

// extractDOCXFn is the DOCX parser; a variable so tests can inject a parser that
// panics.
var extractDOCXFn = extractDOCX

// Extract returns the text of the document at path. It returns ErrNoText for a
// document with no text, ErrTooLarge above the size cap, ErrMalformed,
// ErrExtractorFailed or ErrTimeout for a document that could not be read within
// its bounds, and ctx.Err() when the caller's context ends first.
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

	var res Result
	switch kind {
	case KindPDF:
		f.Close() // the child opens the file itself
		abs, aerr := filepath.Abs(path)
		if aerr != nil {
			return Result{}, aerr
		}
		res, err = extractPDFInChild(ctx, abs, lim)
	case KindDOCX:
		defer f.Close()
		runCtx, cancel := context.WithTimeout(ctx, lim.Timeout)
		defer cancel()
		res, err = safely(func() (Result, error) { return extractDOCXFn(runCtx, f, st.Size(), lim) })
		if err != nil && runCtx.Err() != nil && ctx.Err() == nil {
			err = ErrTimeout
		}
	default:
		f.Close()
		return Result{}, fmt.Errorf("unsupported document kind %q", kind)
	}
	if err != nil {
		return Result{}, err
	}
	res.Text = cleanText(res.Text)
	if !hasContent(res.Text) {
		return Result{}, ErrNoText
	}
	return res, nil
}

// safely runs fn and converts a panic into ErrMalformed.
func safely(fn func() (Result, error)) (res Result, err error) {
	defer func() {
		if r := recover(); r != nil {
			res, err = Result{}, fmt.Errorf("%w: parser panic: %v", ErrMalformed, r)
		}
	}()
	return fn()
}

// appendCapped appends s to b without letting b grow past max bytes and reports
// whether anything was dropped. It is the one place the output cap is enforced.
func appendCapped(b *strings.Builder, s string, max int) (truncated bool) {
	room := max - b.Len()
	if room <= 0 {
		return len(s) > 0
	}
	if len(s) <= room {
		b.WriteString(s)
		return false
	}
	b.WriteString(s[:room])
	return true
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
