package cobrowseclass

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Detector names reported by DetectValue.
const (
	DetectEmail = "email"
	DetectPhone = "phone"
	DetectCard  = "card"
	DetectIBAN  = "iban"
	DetectSSN   = "ssn"
	DetectSIN   = "sin"
)

// MaxDetectBytes bounds the value DetectValue reads. A longer value is an
// error, which callers treat as personal.
const MaxDetectBytes = 64 << 10

// ErrDetect is returned when a value cannot be checked.
var ErrDetect = errors.New("value could not be checked")

var (
	emailRe = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9\-]+(?:\.[A-Za-z0-9\-]+)+`)
	cardRes = []*regexp.Regexp{
		regexp.MustCompile(`^\d{4}[ .-]\d{4}[ .-]\d{4}[ .-]\d{4}[ .-]\d{3}`),
		regexp.MustCompile(`^\d{4}[ .-]\d{4}[ .-]\d{4}[ .-]\d{4}`),
		regexp.MustCompile(`^\d{4}[ .-]\d{6}[ .-]\d{5}`),
		regexp.MustCompile(`^\d{4}[ .-]\d{6}[ .-]\d{4}`),
		regexp.MustCompile(`^\d{4}[ .-]\d{4}[ .-]\d{5}`),
		regexp.MustCompile(`^\d{13,19}`),
	}
	phoneRes = func() []*regexp.Regexp {
		out := make([]*regexp.Regexp, 0, 16)
		// An international number can be written without any separators.
		// The numeric boundary check rejects a prefix of a longer digit run.
		out = append(out, regexp.MustCompile(`^\+\d{10,15}`))
		// Try each group count separately. A trailing year or ZIP must not
		// make a valid shorter phone fail shape or boundary checks.
		for groups := 2; groups <= 6; groups++ {
			out = append(out, regexp.MustCompile(`^\+\d{1,3}(?:[ .-]\(?\d{1,4}\)?){`+strconv.Itoa(groups)+`}`))
		}
		// The first national group may immediately follow the country code
		// in parentheses, and later groups may be compact. Retry group counts
		// so a following number cannot invalidate a shorter phone candidate.
		for groups := 2; groups <= 6; groups++ {
			out = append(out, regexp.MustCompile(`^\+\d{1,3}\(\d{1,4}\)(?:[ .-]?\d{1,4}){`+strconv.Itoa(groups)+`}`))
		}
		for _, shape := range []string{`^\(\d{2,3}\)[ .-]?\d{3,4}[ .-]?\d{3,4}`, `^\d{2}(?:[ .-]\d{2}){4}`, `^\d{3}[ .-]\d{3}[ .-]\d{4}`, `^\d{10,11}`} {
			out = append(out, regexp.MustCompile(shape))
		}
		return out
	}()
	ssnRe  = regexp.MustCompile(`^\d{3}-\d{2}-\d{4}|^\d{3} \d{2} \d{4}|^\d{9}`)
	sinRe  = regexp.MustCompile(`^\d{3}-\d{3}-\d{3}|^\d{3} \d{3} \d{3}|^\d{9}`)
	ibanRe = regexp.MustCompile(`^[A-Za-z]{2}\d{2}(?:[ ]?[A-Za-z0-9]){11,30}`)
)

// DetectValue reports which detectors fire on a field value, sorted and
// without duplicates. It returns names only, never the matched text. An error
// means the value was not checked; callers must treat it as personal.
func DetectValue(v string) ([]string, error) {
	if len(v) > MaxDetectBytes || !utf8.ValidString(v) {
		return nil, ErrDetect
	}
	v = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		switch r {
		case '‐', '‑', '‒', '–', '—', '−':
			return '-'
		}
		return r
	}, v)
	found := map[string]bool{}
	if emailRe.MatchString(v) {
		found[DetectEmail] = true
	}
	if scanIBANCandidates(v) {
		found[DetectIBAN] = true
	}
	for _, re := range cardRes {
		if scanNumericCandidates(v, re, func(m string) bool { return luhn(digitsOnly(m)) }) {
			found[DetectCard] = true
			break
		}
	}
	if scanNumericCandidates(v, ssnRe, func(m string) bool { return ssnValid(digitsOnly(m)) }) {
		found[DetectSSN] = true
	}
	if scanNumericCandidates(v, sinRe, func(m string) bool { return sinValid(digitsOnly(m)) }) {
		found[DetectSIN] = true
	}
	for _, re := range phoneRes {
		if scanNumericCandidates(v, re, func(m string) bool { return phoneShape(m, digitsOnly(m)) }) {
			found[DetectPhone] = true
			break
		}
	}
	out := make([]string, 0, len(found))
	for _, n := range []string{DetectCard, DetectEmail, DetectIBAN, DetectPhone, DetectSIN, DetectSSN} {
		if found[n] {
			out = append(out, n)
		}
	}
	return out, nil
}

// scanIBANCandidates retries each possible country-and-check-digit start.
// A rejected reference token must not consume a valid IBAN after it.
func scanIBANCandidates(s string) bool {
	for i := 0; i+4 <= len(s); i++ {
		if !asciiLetter(s[i]) || !asciiLetter(s[i+1]) || s[i+2] < '0' || s[i+2] > '9' || s[i+3] < '0' || s[i+3] > '9' {
			continue
		}
		loc := ibanRe.FindStringIndex(s[i:])
		if loc != nil && loc[0] == 0 && ibanAny(s[i:i+loc[1]]) {
			return true
		}
	}
	return false
}

func asciiLetter(b byte) bool {
	return b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z'
}

// scanNumericCandidates retries each token start, including starts inside a
// rejected match. The expressions are anchored, so a failed candidate cannot
// consume a valid value that follows it.
func scanNumericCandidates(s string, re *regexp.Regexp, valid func(string) bool) bool {
	for i := 0; i < len(s); i++ {
		if (s[i] < '0' || s[i] > '9') && s[i] != '+' && s[i] != '(' {
			continue
		}
		if i > 0 && s[i-1] >= '0' && s[i-1] <= '9' {
			continue
		}
		loc := re.FindStringIndex(s[i:])
		if loc == nil || loc[0] != 0 {
			continue
		}
		end := i + loc[1]
		if numericBoundary(s, i, end) && valid(s[i:end]) {
			return true
		}
	}
	return false
}

func numericBoundary(s string, start, end int) bool {
	return (start == 0 || s[start-1] < '0' || s[start-1] > '9') &&
		(end == len(s) || s[end] < '0' || s[end] > '9')
}

// ValueClass is the class a typed or key-pressed value adds: personal when any
// detector fires or the value cannot be checked, fill otherwise.
func ValueClass(v string) Class {
	hits, err := DetectValue(v)
	if err != nil || len(hits) > 0 {
		return ClassPersonal
	}
	return ClassFill
}

func digitsOnly(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func luhn(d string) bool {
	sum := 0
	double := false
	for i := len(d) - 1; i >= 0; i-- {
		n := int(d[i] - '0')
		if double {
			n *= 2
			if n > 9 {
				n -= 9
			}
		}
		sum += n
		double = !double
	}
	return sum%10 == 0
}

// ibanAny reports whether some prefix of the match is a valid IBAN. The match
// can run into a following word ("... 3000 and"), so each length is tried.
func ibanAny(m string) bool {
	s := strings.ToUpper(strings.ReplaceAll(m, " ", ""))
	for n := len(s); n >= 15; n-- {
		if n <= 34 && ibanValid(s[:n]) {
			return true
		}
	}
	return false
}

// ibanValid checks length and the ISO 13616 mod-97 remainder.
func ibanValid(s string) bool {
	s = strings.ToUpper(strings.ReplaceAll(s, " ", ""))
	if len(s) < 15 || len(s) > 34 {
		return false
	}
	r := s[4:] + s[:4]
	rem := 0
	for _, c := range r {
		switch {
		case c >= '0' && c <= '9':
			rem = (rem*10 + int(c-'0')) % 97
		case c >= 'A' && c <= 'Z':
			v := int(c-'A') + 10
			rem = (rem*100 + v) % 97
		default:
			return false
		}
	}
	return rem == 1
}

// ssnValid applies the issued-number rules: area not 000, 666 or 9xx, group
// not 00, serial not 0000.
func ssnValid(d string) bool {
	area, group, serial := d[:3], d[3:5], d[5:]
	return area != "000" && area != "666" && area[0] != '9' && group != "00" && serial != "0000"
}

// sinValid is a Canadian social insurance number: Luhn valid and a first digit
// that is issued (not 0 or 8).
func sinValid(d string) bool {
	return d[0] != '0' && d[0] != '8' && luhn(d)
}

// phoneShape accepts 10 to 15 digits that are written as a phone number: a
// leading +, parentheses or separators, or exactly ten or eleven plain digits.
func phoneShape(m, d string) bool {
	if len(d) < 10 || len(d) > 15 {
		return false
	}
	if strings.HasPrefix(m, "+") || strings.ContainsAny(m, "() .-") {
		// A card written in groups is a card, not a phone.
		return !(len(d) >= 13 && luhn(d) && !strings.HasPrefix(m, "+"))
	}
	return len(d) == 10 || len(d) == 11
}
