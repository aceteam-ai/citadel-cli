package redact

import (
	"regexp"
	"sort"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/trust"
)

// Redacted replaces every secret-shaped span that Text removes.
const Redacted = "[redacted]"

var textPatterns = []*regexp.Regexp{
	// A whole PEM private key block, or everything after an unterminated header.
	regexp.MustCompile(`-----BEGIN[A-Z ]*PRIVATE KEY-----[\s\S]*?(?:-----END[A-Z ]*PRIVATE KEY-----|\z)`),
	// Authorization headers, with or without a scheme word.
	regexp.MustCompile(`(?i)\b(?:proxy-)?authorization["']?\s*[:=]\s*(?:basic |bearer |token )?["']?[^\s"',;]+`),
	regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9\-._~+/]{12,}=*`),
	// JSON web tokens.
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{4,}`),
	// name=value pairs whose name looks like a credential.
	regexp.MustCompile(`(?i)[\w.-]*(?:password|passwd|secret|token|api[_-]?key|private[_-]?key|credential|cookie)[\w.-]*["']?\s*[:=]\s*(?:"[^"]*"|'[^']*'|[^\s"',;]+)`),
	// user:password@host in URLs.
	regexp.MustCompile(`://[^/\s:@]+:[^/\s@]+@`),
}

// Text removes credential-shaped spans from free text before it is shown,
// stored or sent anywhere. It is deliberately broad: a false positive costs a
// word, a false negative leaks a credential. Callers must redact the whole
// value before clipping it, so a clip can never leave half a secret behind.
func Text(s string) string {
	if s == "" {
		return s
	}
	spans := make([][2]int, 0, 4)
	for _, f := range trust.CheckSecrets("", s) {
		spans = append(spans, [2]int{f.Start, f.End})
	}
	for _, re := range textPatterns {
		for _, m := range re.FindAllStringIndex(s, -1) {
			spans = append(spans, [2]int{m[0], m[1]})
		}
	}
	if len(spans) > 0 {
		sort.Slice(spans, func(i, j int) bool { return spans[i][0] < spans[j][0] })
		var b strings.Builder
		prev := 0
		for _, sp := range spans {
			if sp[1] <= prev {
				continue
			}
			if sp[0] > prev {
				b.WriteString(s[prev:sp[0]])
			}
			b.WriteString(Redacted)
			prev = sp[1]
		}
		b.WriteString(s[prev:])
		s = b.String()
	}
	// A secret revealed only after replacement (nested or adjacent shapes)
	// suppresses the value rather than risk leaking a fragment.
	if len(trust.CheckSecrets("", s)) != 0 {
		return Redacted
	}
	return s
}
