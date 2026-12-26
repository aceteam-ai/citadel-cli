// Package extract holds the node-side rules of the on-node text extraction
// stage (citadel-cli#1264): which file types are extracted and by which
// extractor chain, when a PDF page needs OCR, and a read-only Plan that reports
// what an extraction run over a tree would do.
//
// This package runs no extractor. The extractors named here (pdftotext,
// antiword, tesseract, ...) run inside the sandboxed extract module on the
// generic sandboxed-module profile (services.RenderSandboxedModuleCompose); a
// node without that module reports these formats as skipped_unsupported, never
// as a failure. Plan uses only the in-process, bounded PDF text-layer reader in
// internal/doctext, and it writes nothing.
package extract

import (
	"path/filepath"
	"sort"
	"strings"
)

// Format names one extractable file type.
type Format string

const (
	FormatPDF   Format = "pdf"
	FormatDOC   Format = "doc"
	FormatDOCX  Format = "docx"
	FormatXLS   Format = "xls"
	FormatXLSX  Format = "xlsx"
	FormatPUB   Format = "pub"
	FormatWPS   Format = "wps"
	FormatMSG   Format = "msg"
	FormatPST   Format = "pst"
	FormatImage Format = "image"
)

// Spec describes how one format is extracted.
type Spec struct {
	Format Format
	// Chain is the ordered list of extractors to try; the next one runs only
	// when the previous one is missing or fails.
	Chain []string
	// OCR is true when the whole file is OCR input (an image). A PDF is not: its
	// pages are OCR'd one by one, only when their own text layer is thin.
	OCR bool
}

// specs is the one table of extractable formats, keyed by lower-case extension.
var specs = map[string]Spec{
	".pdf":  {Format: FormatPDF, Chain: []string{"pdftotext"}},
	".doc":  {Format: FormatDOC, Chain: []string{"antiword", "catdoc", "wvText"}},
	".docx": {Format: FormatDOCX, Chain: []string{"python-docx"}},
	".xls":  {Format: FormatXLS, Chain: []string{"python-calamine", "xls2csv"}},
	".xlsx": {Format: FormatXLSX, Chain: []string{"python-calamine", "xls2csv"}},
	".pub":  {Format: FormatPUB, Chain: []string{"pub2raw"}},
	".wps":  {Format: FormatWPS, Chain: []string{"wps2text"}},
	".msg":  {Format: FormatMSG, Chain: []string{"extract-msg"}},
	".pst":  {Format: FormatPST, Chain: []string{"readpst"}},
	".jpg":  {Format: FormatImage, Chain: []string{"tesseract"}, OCR: true},
	".jpeg": {Format: FormatImage, Chain: []string{"tesseract"}, OCR: true},
}

// PDFPageOCRChain is how one thin PDF page is OCR'd: render it to a grey
// raster, then recognise it single-threaded.
var PDFPageOCRChain = []string{"pdftoppm", "tesseract"}

// SpecFor returns the extraction spec for path by its extension
// (case-insensitive), and false when the type is not extracted.
func SpecFor(path string) (Spec, bool) {
	s, ok := specs[strings.ToLower(filepath.Ext(path))]
	if !ok {
		return Spec{}, false
	}
	s.Chain = append([]string(nil), s.Chain...)
	return s, true
}

// Extensions lists every extracted extension, sorted.
func Extensions() []string {
	out := make([]string, 0, len(specs))
	for ext := range specs {
		out = append(out, ext)
	}
	sort.Strings(out)
	return out
}

// ThinPageChars is the per-page OCR threshold: a PDF page whose own text layer
// holds fewer non-whitespace characters than this is OCR'd. The decision is per
// page, never per file, so a typed cover sheet does not hide the scanned pages
// behind it.
const ThinPageChars = 100

// PageNeedsOCR reports whether a page with nonSpace non-whitespace characters
// in its text layer needs OCR. A negative count (an unreadable text layer)
// needs OCR too.
func PageNeedsOCR(nonSpace int) bool {
	return nonSpace < ThinPageChars
}

// OCRPages returns the 1-based numbers of the pages that need OCR, given each
// page's non-whitespace character count in order.
func OCRPages(pageChars []int) []int {
	var out []int
	for i, n := range pageChars {
		if PageNeedsOCR(n) {
			out = append(out, i+1)
		}
	}
	return out
}
