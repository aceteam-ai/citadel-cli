package doctext

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/ledongthuc/pdf"
)

// childModePageStats is the child's first argument for PDFPageChars.
const childModePageStats = "pdf-pages"

// UnreadablePage marks a page whose text layer could not be read at all. A
// caller deciding OCR treats it like a page with no text.
const UnreadablePage = -1

// PageStats is the per-page size of a PDF's text layer.
type PageStats struct {
	// Chars holds, for each page in order, the number of non-whitespace runes in
	// that page's text layer after the same cleaning Extract applies, or
	// UnreadablePage.
	Chars []int
	// Truncated is true when the document has more than Limits.MaxPages pages and
	// only the first MaxPages were measured.
	Truncated bool
}

// PDFPageChars measures each page's text layer without keeping the text. It is
// the read-only input to a per-page OCR decision: a page whose own text layer is
// thin needs OCR even when another page of the same file has plenty of text.
// It runs in the same bounded child as Extract and returns the same errors,
// except that a PDF with pages but no text is not ErrNoText here: every page is
// simply reported with zero characters. A PDF with no pages is ErrNoText.
func PDFPageChars(ctx context.Context, path string, lim Limits) (PageStats, error) {
	lim = lim.withDefaults()
	lim.pageStats = true
	st, err := os.Stat(path)
	if err != nil {
		return PageStats{}, err
	}
	if !st.Mode().IsRegular() {
		return PageStats{}, errors.New("not a regular file")
	}
	if st.Size() > lim.MaxFileBytes {
		return PageStats{}, ErrTooLarge
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return PageStats{}, err
	}
	// Each page is at most 11 bytes ("-1" or a count, plus a separator).
	data, err := runPDFChild(ctx, abs, lim, 1+lim.MaxPages*12)
	if err != nil {
		return PageStats{}, err
	}
	ps, err := decodePageStats(data)
	if err != nil {
		return PageStats{}, fmt.Errorf("%w: %v", ErrExtractorFailed, err)
	}
	return ps, nil
}

// pdfPageChars is the child side of PDFPageChars.
func pdfPageChars(ctx context.Context, r io.ReaderAt, size int64, maxPages int) (PageStats, error) {
	rd, err := pdf.NewReader(r, size)
	if err != nil {
		return PageStats{}, fmt.Errorf("%w: PDF: %v", ErrMalformed, err)
	}
	pages := rd.NumPage()
	if pages <= 0 {
		return PageStats{}, ErrNoText
	}
	var ps PageStats
	if pages > maxPages {
		pages = maxPages
		ps.Truncated = true
	}
	ps.Chars = make([]int, 0, pages)
	for i := 1; i <= pages; i++ {
		if err := ctx.Err(); err != nil {
			return PageStats{}, err
		}
		n, err := pageChars(rd.Page(i))
		if err != nil {
			n = UnreadablePage
		}
		ps.Chars = append(ps.Chars, n)
	}
	return ps, nil
}

// pageChars reads one page, converting a parser panic into an error so one bad
// page does not discard the measurements of the others.
func pageChars(p pdf.Page) (n int, err error) {
	defer func() {
		if r := recover(); r != nil {
			n, err = 0, fmt.Errorf("parser panic: %v", r)
		}
	}()
	txt, err := p.GetPlainText(nil)
	if err != nil {
		return 0, err
	}
	return NonSpaceRunes(cleanText(txt)), nil
}

// NonSpaceRunes counts the runes of s that are not whitespace.
func NonSpaceRunes(s string) int {
	n := 0
	for _, r := range s {
		if !unicode.IsSpace(r) {
			n++
		}
	}
	return n
}

// encodePageStats writes the truncation header byte and comma-separated counts.
func encodePageStats(ps PageStats) []byte {
	header := byte('0')
	if ps.Truncated {
		header = '1'
	}
	parts := make([]string, len(ps.Chars))
	for i, n := range ps.Chars {
		parts[i] = strconv.Itoa(n)
	}
	return append([]byte{header}, strings.Join(parts, ",")...)
}

// decodePageStats parses what encodePageStats wrote. data[0] is already known to
// be a valid header byte.
func decodePageStats(data []byte) (PageStats, error) {
	ps := PageStats{Truncated: data[0] == '1'}
	body := string(data[1:])
	if body == "" {
		return PageStats{}, errors.New("page statistics are empty")
	}
	for _, f := range strings.Split(body, ",") {
		n, err := strconv.Atoi(f)
		if err != nil || n < UnreadablePage {
			return PageStats{}, errors.New("unreadable page statistics")
		}
		ps.Chars = append(ps.Chars, n)
	}
	return ps, nil
}
