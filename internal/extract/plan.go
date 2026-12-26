package extract

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/doctext"
)

// noiseDirs are skipped exactly as FILE_INDEX skips them.
var noiseDirs = map[string]bool{
	".git": true, "node_modules": true, "__pycache__": true, ".venv": true, "vendor": true,
}

// sniffBytes is how much of a file with an unknown extension is read to tell
// text from binary, the same NUL test FILE_INDEX applies.
const sniffBytes = 8 << 10

// Count is a file count and its total size.
type Count struct {
	Files int   `json:"files"`
	Bytes int64 `json:"bytes"`
}

func (c *Count) add(size int64) {
	c.Files++
	c.Bytes += size
}

// Unsupported counts files no extractor handles and FILE_INDEX does not read as
// text. An extraction run reports each as skipped_unsupported.
type Unsupported struct {
	Count
	ByExtension map[string]int `json:"by_extension,omitempty"`
}

// PDFPlan is the per-page OCR estimate over the PDFs in the tree.
type PDFPlan struct {
	Files int `json:"files"`
	// Pages is the number of pages measured.
	Pages int `json:"pages"`
	// OCRPages counts pages whose own text layer is thin (PageNeedsOCR).
	OCRPages int `json:"ocr_pages"`
	// FilesWithOCRPages counts PDFs with at least one such page.
	FilesWithOCRPages int `json:"files_with_ocr_pages"`
	// FullyDigital counts PDFs whose every measured page has a text layer.
	FullyDigital int `json:"fully_digital"`
	// Truncated counts PDFs with more pages than the measured limit.
	Truncated int `json:"truncated"`
	// Unmeasured counts PDFs that could not be measured (too large, malformed,
	// timed out); their pages are not in the totals.
	Unmeasured int `json:"unmeasured"`
}

// Skipped counts what the walk did not look at.
type Skipped struct {
	Symlinks   int `json:"symlinks"`
	NonRegular int `json:"non_regular"`
	NoiseDirs  int `json:"noise_dirs"`
	Unreadable int `json:"unreadable"`
}

// Report is the outcome of Plan.
type Report struct {
	Root  string `json:"root"`
	Files int    `json:"files"`
	Bytes int64  `json:"bytes"`
	// Formats counts the files each extractor chain would handle.
	Formats map[Format]*Count `json:"formats"`
	// Text counts files FILE_INDEX already reads as text, which need no
	// extraction.
	Text        Count       `json:"text"`
	Unsupported Unsupported `json:"skipped_unsupported"`
	PDF         PDFPlan     `json:"pdf"`
	// OCRPagesEstimate is the number of OCR units the run would do: thin PDF
	// pages plus one per image file.
	OCRPagesEstimate int     `json:"ocr_pages_estimate"`
	Skipped          Skipped `json:"skipped"`
}

// PlanOptions configures Plan. The zero value is usable.
type PlanOptions struct {
	// PDFLimits bounds each PDF measurement (doctext defaults when zero).
	PDFLimits doctext.Limits
	// PDFPageChars measures one PDF; nil uses doctext.PDFPageChars. Tests inject
	// it.
	PDFPageChars func(ctx context.Context, path string, lim doctext.Limits) (doctext.PageStats, error)
}

// Plan walks root (a directory or one file) and reports what an extraction run
// would do, without writing anything: no sidecar, no index row, no cache. It
// does not follow symlinks below root and skips the same noise directories as
// FILE_INDEX. Per-file problems are counted, never fatal; only the caller's
// cancellation or an unreadable root ends the walk with an error.
func Plan(ctx context.Context, root string, opts PlanOptions) (Report, error) {
	measure := opts.PDFPageChars
	if measure == nil {
		measure = doctext.PDFPageChars
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return Report{}, err
	}
	// The operator named root, so a symlinked root is resolved once; nothing
	// below it is followed.
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return Report{}, err
	}
	rep := Report{Root: resolved, Formats: map[Format]*Count{}}
	err = filepath.WalkDir(resolved, func(p string, d fs.DirEntry, werr error) error {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if werr != nil {
			if p == resolved {
				return werr
			}
			rep.Skipped.Unreadable++
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if p != resolved && noiseDirs[d.Name()] {
				rep.Skipped.NoiseDirs++
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			rep.Skipped.Symlinks++
			return nil
		}
		if !d.Type().IsRegular() {
			rep.Skipped.NonRegular++
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			rep.Skipped.Unreadable++
			return nil
		}
		size := info.Size()
		rep.Files++
		rep.Bytes += size

		spec, ok := SpecFor(p)
		if !ok {
			text, serr := looksLikeText(p)
			switch {
			case serr != nil:
				rep.Skipped.Unreadable++
			case text:
				rep.Text.add(size)
			default:
				rep.Unsupported.add(size)
				if rep.Unsupported.ByExtension == nil {
					rep.Unsupported.ByExtension = map[string]int{}
				}
				ext := strings.ToLower(filepath.Ext(p))
				if ext == "" {
					ext = "(none)"
				}
				rep.Unsupported.ByExtension[ext]++
			}
			return nil
		}
		c := rep.Formats[spec.Format]
		if c == nil {
			c = &Count{}
			rep.Formats[spec.Format] = c
		}
		c.add(size)
		switch {
		case spec.OCR:
			rep.OCRPagesEstimate++
		case spec.Format == FormatPDF:
			if merr := planPDF(ctx, &rep.PDF, measure, p, opts.PDFLimits); merr != nil {
				return merr
			}
		}
		return nil
	})
	if err != nil {
		return Report{}, err
	}
	rep.OCRPagesEstimate += rep.PDF.OCRPages
	return rep, nil
}

// planPDF adds one PDF's page measurements to pp. It returns an error only for
// the caller's cancellation.
func planPDF(ctx context.Context, pp *PDFPlan, measure func(context.Context, string, doctext.Limits) (doctext.PageStats, error), path string, lim doctext.Limits) error {
	pp.Files++
	ps, err := measure(ctx, path, lim)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		pp.Unmeasured++
		return nil
	}
	thin := len(OCRPages(ps.Chars))
	pp.Pages += len(ps.Chars)
	pp.OCRPages += thin
	if thin > 0 {
		pp.FilesWithOCRPages++
	} else {
		pp.FullyDigital++
	}
	if ps.Truncated {
		pp.Truncated++
	}
	return nil
}

// looksLikeText reports whether the start of the file holds no NUL byte.
func looksLikeText(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	buf := make([]byte, sniffBytes)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return false, err
	}
	return bytes.IndexByte(buf[:n], 0) < 0, nil
}
