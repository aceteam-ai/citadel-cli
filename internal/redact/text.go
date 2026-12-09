package redact

import (
	"regexp"
	"sort"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/trust"
)

// Redacted replaces every secret-shaped span that Text removes.
const Redacted = "[redacted]"

// Every pattern is a plain RE2 expression (linear time) with no nested
// quantifiers. A quote may be a bare quote or a backslash-escaped quote, so
// text that was still JSON-encoded is covered too.
const (
	q       = `(?:\\?["'])?`                                    // optional (escaped) quote
	quoted  = `(?:\\"[^"\\]*\\"|\\'[^'\\]*\\'|"[^"]*"|'[^']*')` // a complete quoted value
	bare    = `[^\s"',;\\]+`
	valuePt = `(?:` + quoted + `|` + bare + `)`
)

var textPatterns = []*regexp.Regexp{
	// A whole PEM private key block, or everything after an unterminated header.
	regexp.MustCompile(`-----BEGIN[A-Z ]*PRIVATE KEY-----[\s\S]*?(?:-----END[A-Z ]*PRIVATE KEY-----|\z)`),
	// Authorization headers: quote, then scheme word, then the value.
	regexp.MustCompile(`(?i)\b(?:proxy-)?authorization` + q + `\s*[:=]\s*` + q + `(?:basic |bearer |token )?` + q + valuePt),
	regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9\-._~+/]{12,}=*`),
	// JSON web tokens.
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{4,}`),
	// name=value pairs whose name looks like a credential.
	regexp.MustCompile(`(?i)[\w.-]*(?:password|passwd|secret|token|api[_-]?key|private[_-]?key|credential|cookie)[\w.-]*` + q + `\s*[:=]\s*` + valuePt),
	// --password X, --api-key X (a space instead of =).
	regexp.MustCompile(`(?i)--[\w-]*(?:password|passwd|secret|token|api-?key)[\w-]*\s+` + valuePt),
	// sshpass -p X and sshpass -pX.
	regexp.MustCompile(`(?i)\bsshpass\s+-p\s*` + valuePt),
	// curl/wget style user:password arguments.
	regexp.MustCompile(`(?i)(?:^|\s)(?:-u|--user)(?:\s+|=)(?:` + quoted + `|[^\s:"'\\]+:[^\s]+)`),
	// user:password@host in URLs.
	regexp.MustCompile(`://[^/\s:@]+:[^/\s@]+@`),
	// Vendor key prefixes not covered by the shared secret detector.
	regexp.MustCompile(`\bsk-(?:proj-|ant-)[A-Za-z0-9_-]{16,}`),
	regexp.MustCompile(`\bsk-[A-Za-z0-9]{32,}`),
	regexp.MustCompile(`\bhf_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`\bnpm_[A-Za-z0-9]{20,}`),
	// A 40 character AWS secret next to its key name.
	regexp.MustCompile(`(?i)aws_?secret(?:_?access)?_?key` + q + `\s*[:=]\s*` + q + `[A-Za-z0-9/+=]{40}`),
}

// span returns the sorted, merged secret-shaped spans of s.
func spans(s string) [][2]int {
	var all [][2]int
	for _, f := range trust.CheckSecrets("", s) {
		all = append(all, [2]int{f.Start, f.End})
	}
	for _, re := range textPatterns {
		for _, m := range re.FindAllStringIndex(s, -1) {
			all = append(all, [2]int{m[0], m[1]})
		}
	}
	if len(all) == 0 {
		return nil
	}
	sort.Slice(all, func(i, j int) bool { return all[i][0] < all[j][0] })
	merged := all[:1]
	for _, sp := range all[1:] {
		last := &merged[len(merged)-1]
		if sp[0] <= last[1] {
			if sp[1] > last[1] {
				last[1] = sp[1]
			}
			continue
		}
		merged = append(merged, sp)
	}
	return merged
}

// Text removes credential-shaped spans from free text before it is shown,
// stored or sent anywhere. It is deliberately broad for the shapes it knows,
// and it knows a fixed list: see docs/session-transcript-reader.md for what it
// does not recognize (for example a bare high-entropy string with no key name
// or prefix). Callers must redact the whole value before clipping it, so a
// clip can never leave half a secret behind.
func Text(s string) string { return Range(s, 0, len(s)) }

// Range returns the redacted rendering of s[from:to]. The spans are found on
// all of s, and any span that touches the range is replaced whole, even where
// it extends past either end. A caller that wants only the head or tail of a
// large value can therefore pass a window that reaches past the range by more
// than the longest secret it cares about, and still never see a fragment at
// the cut. from and to must be on rune boundaries.
func Range(s string, from, to int) string {
	if from < 0 {
		from = 0
	}
	if to > len(s) {
		to = len(s)
	}
	if from >= to {
		return ""
	}
	var b strings.Builder
	prev := from
	for _, sp := range spans(s) {
		if sp[1] <= from {
			continue
		}
		if sp[0] >= to {
			break
		}
		if sp[0] > prev {
			b.WriteString(s[prev:sp[0]])
		}
		b.WriteString(Redacted)
		prev = sp[1]
	}
	if prev < to {
		b.WriteString(s[prev:to])
	}
	out := b.String()
	// A secret revealed only after replacement (nested or adjacent shapes)
	// suppresses the value rather than risk leaking a fragment.
	if len(trust.CheckSecrets("", out)) != 0 {
		return Redacted
	}
	return out
}
