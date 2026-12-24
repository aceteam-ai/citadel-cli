package doctext

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"io"
	"strings"
)

func malformedDOCX(format string, args ...any) error {
	return fmt.Errorf("%w: DOCX: %s", ErrMalformed, fmt.Sprintf(format, args...))
}

// docxEntryCount reads the entry count from the end-of-central-directory record
// without building the archive index, so an archive with hundreds of thousands
// of entries is refused before zip.NewReader allocates for them. ok is false
// when no record is found.
func docxEntryCount(r io.ReaderAt, size int64) (count int, ok bool) {
	const eocdLen, maxComment = 22, 1 << 16
	tail := int64(eocdLen + maxComment)
	if tail > size {
		tail = size
	}
	buf := make([]byte, tail)
	if _, err := r.ReadAt(buf, size-tail); err != nil && err != io.EOF {
		return 0, false
	}
	i := bytes.LastIndex(buf, []byte("PK\x05\x06"))
	if i < 0 || i+eocdLen > len(buf) {
		return 0, false
	}
	return int(binary.LittleEndian.Uint16(buf[i+10:])), true
}

// extractDOCX reads the body text of word/document.xml. Paragraphs become
// blank-line separated blocks so the chunker splits on them. Headers, footers,
// footnotes and embedded objects are not read.
func extractDOCX(ctx context.Context, r io.ReaderAt, size int64, lim Limits) (Result, error) {
	n, ok := docxEntryCount(r, size)
	if !ok {
		return Result{}, malformedDOCX("no central directory")
	}
	// 0xFFFF marks a zip64 count, which a real DOCX never needs.
	if n > maxDocxEntries || n == 0xFFFF {
		return Result{}, malformedDOCX("too many archive entries")
	}
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return Result{}, malformedDOCX("%v", err)
	}
	var doc *zip.File
	for _, f := range zr.File {
		if f.Name == "word/document.xml" {
			doc = f
			break
		}
	}
	if doc == nil {
		return Result{}, malformedDOCX("no word/document.xml")
	}
	rc, err := doc.Open()
	if err != nil {
		return Result{}, malformedDOCX("%v", err)
	}
	defer rc.Close()

	dec := xml.NewDecoder(io.LimitReader(rc, maxDocxEntryBytes))
	var b strings.Builder
	res := Result{Method: MethodDOCXXML}
	inText := false
	depth := 0
	add := func(s string) {
		if appendCapped(&b, s, lim.MaxTextBytes) {
			res.Truncated = true
		}
	}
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
			return Result{}, malformedDOCX("%v", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if depth++; depth > maxDocxDepth {
				return Result{}, malformedDOCX("elements nested too deeply")
			}
			switch t.Name.Local {
			case "t":
				inText = true
			case "tab":
				add("\t")
			case "br", "cr":
				add("\n")
			}
		case xml.EndElement:
			depth--
			switch t.Name.Local {
			case "t":
				inText = false
			case "p":
				add("\n\n")
			}
		case xml.CharData:
			if inText {
				add(string(t))
			}
		}
		if res.Truncated {
			break
		}
	}
	res.Text = b.String()
	return res, nil
}
