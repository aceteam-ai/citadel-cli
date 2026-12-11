package doctext

import (
	"archive/zip"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
)

// extractDOCX reads the body text of word/document.xml. Paragraphs become
// blank-line separated blocks so the chunker splits on them. Headers, footers,
// footnotes and embedded objects are not read.
func extractDOCX(ctx context.Context, r io.ReaderAt, size int64, lim Limits) (Result, error) {
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return Result{}, fmt.Errorf("malformed DOCX: %w", err)
	}
	if len(zr.File) > maxDocxEntries {
		return Result{}, errors.New("malformed DOCX: too many archive entries")
	}
	var doc *zip.File
	for _, f := range zr.File {
		if f.Name == "word/document.xml" {
			doc = f
			break
		}
	}
	if doc == nil {
		return Result{}, errors.New("malformed DOCX: no word/document.xml")
	}
	rc, err := doc.Open()
	if err != nil {
		return Result{}, fmt.Errorf("malformed DOCX: %w", err)
	}
	defer rc.Close()

	dec := xml.NewDecoder(io.LimitReader(rc, maxDocxEntryBytes))
	var b strings.Builder
	res := Result{Method: MethodDOCXXML}
	inText := false
	for n := 0; ; n++ {
		if n%256 == 0 {
			if err := ctx.Err(); err != nil {
				return Result{}, err
			}
		}
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return Result{}, fmt.Errorf("malformed DOCX: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "t":
				inText = true
			case "tab":
				b.WriteByte('\t')
			case "br", "cr":
				b.WriteByte('\n')
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "t":
				inText = false
			case "p":
				b.WriteString("\n\n")
			}
		case xml.CharData:
			if inText {
				b.Write(t)
			}
		}
		if b.Len() >= lim.MaxTextBytes {
			res.Truncated = true
			break
		}
	}
	res.Text = b.String()
	if len(res.Text) > lim.MaxTextBytes {
		res.Text = res.Text[:lim.MaxTextBytes]
		res.Truncated = true
	}
	return res, nil
}
