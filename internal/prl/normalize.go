package prl

import (
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Field names. The set is closed; a field map naming anything else is refused.
const (
	FieldName         = "name"
	FieldDOB          = "dob"
	FieldPostalCode   = "postal_code"
	FieldHealthNumber = "health_number"
)

// fieldOrder is the fixed order fields enter the deterministic key and the CLK.
var fieldOrder = []string{FieldName, FieldDOB, FieldPostalCode, FieldHealthNumber}

// OptionalField reports whether f is one of the optional fields.
func OptionalField(f string) bool {
	return f == FieldPostalCode || f == FieldHealthNumber
}

// NormalizeName folds accents (NFKD, combining marks dropped), lowercases,
// turns every non a-z rune into a space and collapses runs of spaces.
func NormalizeName(s string) string {
	var b strings.Builder
	space := false
	for _, r := range norm.NFKD.String(s) {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		r = unicode.ToLower(r)
		if r >= 'a' && r <= 'z' {
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = false
			b.WriteRune(r)
			continue
		}
		space = true
	}
	return b.String()
}

// dobLayouts are the accepted date of birth spellings. Day-first and
// month-first slash dates are ambiguous and refused.
var dobLayouts = []string{"2006-01-02", "2006/01/02", "20060102"}

// NormalizeDOB returns YYYYMMDD, or "" for an unparseable or implausible date.
func NormalizeDOB(s string) string {
	s = strings.TrimSpace(s)
	for _, layout := range dobLayouts {
		if len(s) != len(layout) {
			continue
		}
		t, err := time.Parse(layout, s)
		if err != nil {
			continue
		}
		if t.Year() < 1850 || t.Year() > 2200 {
			return ""
		}
		return t.Format("20060102")
	}
	return ""
}

// NormalizePostal keeps ASCII letters (uppercased) and digits.
func NormalizePostal(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9', r >= 'A' && r <= 'Z':
			b.WriteRune(r)
		case r >= 'a' && r <= 'z':
			b.WriteRune(r - 'a' + 'A')
		}
	}
	return b.String()
}

// NormalizeHealthNumber keeps ASCII digits only.
func NormalizeHealthNumber(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Normalize applies the rule for field f.
func Normalize(f, s string) string {
	switch f {
	case FieldName:
		return NormalizeName(s)
	case FieldDOB:
		return NormalizeDOB(s)
	case FieldPostalCode:
		return NormalizePostal(s)
	case FieldHealthNumber:
		return NormalizeHealthNumber(s)
	}
	return ""
}
