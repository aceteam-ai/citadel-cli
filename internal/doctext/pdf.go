package doctext

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/ledongthuc/pdf"
)

// extractPDF reads the text layer page by page. It never renders or OCRs, so a
// scanned PDF yields no text and the caller sees ErrNoText. It runs only inside
// the extraction child (child.go), whose memory ceiling and the parent's
// deadline bound what the parser itself cannot.
func extractPDF(ctx context.Context, r io.ReaderAt, size int64, lim Limits) (Result, error) {
	rd, err := pdf.NewReader(r, size)
	if err != nil {
		return Result{}, fmt.Errorf("%w: PDF: %v", ErrMalformed, err)
	}
	pages := rd.NumPage()
	if pages <= 0 {
		return Result{}, ErrNoText
	}
	res := Result{Method: MethodPDFTextLayer}
	if pages > lim.MaxPages {
		pages = lim.MaxPages
		res.Truncated = true
	}
	var b strings.Builder
	var lastErr error
	readable := 0
	for i := 1; i <= pages; i++ {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		txt, err := rd.Page(i).GetPlainText(nil)
		if err != nil {
			// One unreadable page must not discard the rest of the document.
			lastErr = err
			continue
		}
		readable++
		if b.Len() > 0 && appendCapped(&b, "\n\n", lim.MaxTextBytes) {
			res.Truncated = true
			break
		}
		if appendCapped(&b, txt, lim.MaxTextBytes) {
			res.Truncated = true
			break
		}
	}
	if readable == 0 && lastErr != nil {
		return Result{}, fmt.Errorf("%w: PDF: %v", ErrMalformed, lastErr)
	}
	res.Text = b.String()
	return res, nil
}
