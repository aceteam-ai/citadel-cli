package sessiontranscript

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aceteam-ai/citadel-cli/internal/redact"
	"github.com/aceteam-ai/citadel-cli/internal/trust"
)

const withheld = "withheld: possible secret"

var messageID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// rawTurn is what an adapter extracts. Nothing in it has been redacted or
// clipped yet; finalize is the only way it becomes a Turn.
type rawTurn struct {
	role      string
	at        string
	text      string
	messageID string
	calls     []string // rendered tool calls
	results   []string // tool result bodies
}

// cutBytes keeps at most max bytes of s, on a rune boundary, and ends with
// the visible marker when anything was removed.
func cutBytes(s string, max int) (string, bool) {
	if len(s) <= max {
		return s, false
	}
	keep := max - len(TruncationMarker)
	if keep < 0 {
		keep = 0
	}
	for keep > 0 && !utf8.RuneStart(s[keep]) {
		keep--
	}
	return s[:keep] + TruncationMarker, true
}

func headTail(s string, edge int) string {
	if len(s) <= 2*edge {
		return s
	}
	head, tail := edge, len(s)-edge
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	for tail < len(s) && !utf8.RuneStart(s[tail]) {
		tail++
	}
	return s[:head] + fmt.Sprintf("…[%d bytes omitted]…", tail-head) + s[tail:]
}

// finalize redacts first and clips second, so a clip can never leave a
// fragment of a secret that straddled the cut.
func finalize(r rawTurn) Turn {
	t := Turn{Role: r.role}
	if at, err := time.Parse(time.RFC3339Nano, r.at); err == nil {
		t.Time = at.UTC().Format(time.RFC3339Nano)
	}
	if messageID.MatchString(r.messageID) {
		t.HarnessMessageID = r.messageID
	}
	var cut bool
	t.Text, cut = cutBytes(redact.Text(r.text), MaxTurnTextBytes)
	t.Truncated = cut
	var parts []string
	for _, call := range r.calls {
		c, _ := cutBytes(redact.Text(call), maxToolCallBytes)
		parts = append(parts, "call: "+c)
	}
	for _, res := range r.results {
		body := headTail(redact.Text(res), ToolEdgeBytes)
		parts = append(parts, fmt.Sprintf("result (%d bytes): %s", len(res), body))
	}
	if len(parts) > 0 {
		var s bool
		t.ToolSummary, s = cutBytes(strings.Join(parts, "\n"), maxToolSummary)
		t.Truncated = t.Truncated || s
	}
	return t
}

func marshaledLen(t Turn) int {
	raw, err := json.Marshal(t)
	if err != nil {
		return MaxPageBytes
	}
	return len(raw)
}

// fit shrinks a turn until its marshaled form is within budget. JSON escaping
// can multiply a text several times over, so the byte caps alone do not bound
// the page.
func fit(t Turn, budget int) Turn {
	for marshaledLen(t) > budget {
		t.Truncated = true
		switch {
		case len(t.ToolSummary) > len(t.Text) && len(t.ToolSummary) > len(TruncationMarker):
			t.ToolSummary, _ = cutBytes(t.ToolSummary, len(t.ToolSummary)*3/4)
		case len(t.Text) > len(TruncationMarker):
			t.Text, _ = cutBytes(t.Text, len(t.Text)*3/4)
		default:
			t.Text, t.ToolSummary = TruncationMarker, ""
			return t
		}
	}
	return t
}

// Digest returns the scrubbed one-line form of a turn's text, at most
// DigestRunes runes. The input should already have passed redact.Text; the
// result is checked again after clipping.
func Digest(text string) string {
	text = redact.Text(text)
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, text)
	text = strings.Join(strings.Fields(text), " ")
	if r := []rune(text); len(r) > DigestRunes {
		text = string(r[:DigestRunes])
	}
	if len(trust.CheckSecrets("", text)) != 0 {
		return withheld
	}
	return text
}
