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

// digestRedact is a seam so a test can prove the post-clip recheck stands on
// its own.
var digestRedact = redact.Text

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

// redactMargin is how far past a kept range the redaction window reaches. A
// secret that starts inside the range is replaced whole as long as it is no
// longer than this. Redaction therefore costs a bounded amount per turn no
// matter how large the harness line is.
const redactMargin = 8 << 10

func runeStart(s string, i int) int {
	if i >= len(s) {
		return len(s)
	}
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return i
}

// redactHead returns the redacted first keep bytes of s and whether s was cut.
// Spans that touch the cut are replaced whole, so redaction always comes
// before the clip.
func redactHead(s string, keep int) (string, bool) {
	if len(s) <= keep {
		return redact.Text(s), false
	}
	to := runeStart(s, keep)
	window := s[:runeStart(s, min(len(s), keep+redactMargin))]
	return redact.Range(window, 0, to), true
}

// redactTail returns the redacted last keep bytes of s and whether s was cut.
func redactTail(s string, keep int) (string, bool) {
	if len(s) <= keep {
		return redact.Text(s), false
	}
	lo := runeStart(s, max(0, len(s)-keep-redactMargin))
	from := runeStart(s, len(s)-keep) - lo
	return redact.Range(s[lo:], from, len(s)-lo), true
}

// finalize is the only way a rawTurn becomes a Turn. Every string is redacted
// before it is clipped or collapsed, so a clip can never leave part of a
// secret behind.
func finalize(r rawTurn) Turn {
	t := Turn{Role: r.role}
	if at, err := time.Parse(time.RFC3339Nano, r.at); err == nil {
		t.Time = at.UTC().Format(time.RFC3339Nano)
	}
	if messageID.MatchString(r.messageID) {
		t.HarnessMessageID = r.messageID
	}
	if len(r.text) <= MaxTurnTextBytes {
		t.Text, t.Truncated = cutBytes(redact.Text(r.text), MaxTurnTextBytes)
	} else {
		head, _ := redactHead(r.text, MaxTurnTextBytes-len(TruncationMarker))
		t.Text, _ = cutBytes(head+TruncationMarker, MaxTurnTextBytes)
		t.Truncated = true
	}
	var parts []string
	for _, call := range r.calls {
		c, cut := redactHead(call, maxToolCallBytes-len(TruncationMarker))
		if cut {
			c += TruncationMarker
		}
		parts = append(parts, "call: "+c)
	}
	for _, res := range r.results {
		var body string
		if len(res) <= 2*ToolEdgeBytes {
			body = redact.Text(res)
		} else {
			head, _ := redactHead(res, ToolEdgeBytes)
			tail, _ := redactTail(res, ToolEdgeBytes)
			body = head + fmt.Sprintf("…[%d bytes omitted]…", len(res)-2*ToolEdgeBytes) + tail
		}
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
	text = digestRedact(text)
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
