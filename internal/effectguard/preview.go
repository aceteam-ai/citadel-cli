package effectguard

import (
	"bytes"
	"io"
	"mime"
	"mime/multipart"
	"net/url"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxPreviewBodyBytes   = 8 << 10
	maxPreviewFields      = 16
	maxPreviewFieldBytes  = 64
	maxPreviewNamesBytes  = 512
	maxPreviewContentType = 256
)

// previewFormFieldNames reads a small form body only long enough to derive
// names. Unknown, malformed or oversized input yields no preview. Values and
// the body itself are never retained in the held table.
func previewFormFieldNames(contentType string, body []byte) []string {
	if len(body) == 0 || len(body) > maxPreviewBodyBytes || len(contentType) > maxPreviewContentType {
		return nil
	}
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil
	}
	names := make(map[string]struct{})
	nameBytes := 0
	add := func(name string) bool {
		if !validPreviewFieldName(name) {
			return false
		}
		if _, exists := names[name]; exists {
			return true
		}
		nameBytes += len(name)
		if len(names) >= maxPreviewFields || nameBytes > maxPreviewNamesBytes {
			return false
		}
		names[name] = struct{}{}
		return true
	}
	switch mediaType {
	case "application/x-www-form-urlencoded":
		for _, pair := range strings.Split(string(body), "&") {
			if strings.Contains(pair, ";") {
				return nil
			}
			rawName, rawValue, ok := strings.Cut(pair, "=")
			if !ok || !validPreviewValueEscapes(rawValue) {
				return nil
			}
			name, err := url.QueryUnescape(rawName)
			if err != nil || !add(name) {
				return nil
			}
		}
	case "multipart/form-data":
		boundary := params["boundary"]
		if boundary == "" {
			return nil
		}
		r := multipart.NewReader(bytes.NewReader(body), boundary)
		for parts := 0; ; parts++ {
			if parts >= maxPreviewFields+1 {
				return nil
			}
			part, err := r.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil || !add(part.FormName()) {
				return nil
			}
			_ = part.Close()
		}
	default:
		return nil
	}
	out := make([]string, 0, len(names))
	for name := range names {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Check value escapes without decoding or retaining the value. A malformed
// form must not produce a partial field-name preview.
func validPreviewValueEscapes(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] != '%' {
			continue
		}
		if i+2 >= len(value) || !previewHex(value[i+1]) || !previewHex(value[i+2]) {
			return false
		}
		i += 2
	}
	return true
}

func previewHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func validPreviewFieldName(name string) bool {
	if len(name) == 0 || len(name) > maxPreviewFieldBytes || !utf8.ValidString(name) || strings.TrimSpace(name) == "" {
		return false
	}
	for _, r := range name {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			return false
		}
	}
	return true
}
