package sessiontranscript

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/redact"
)

type outcome int

const (
	outIgnore  outcome = iota // not a conversation line (metadata, mirrored events)
	outTurn                   // one turn
	outShape                  // a known line type whose shape was not recognized
	outVersion                // a turn from an unsupported schema version
)

// adapter turns one complete line into at most one raw turn. The adapter
// version tag changes whenever the mapping changes. The tested harness is the
// release line the synthetic fixtures were modelled on, not a claim about
// live files.
type adapter struct {
	harness string
	tag     string
	tested  string
	parse   func(line []byte) (rawTurn, outcome)
	// head extracts a schema version from the first line of a file, when the
	// harness records it only there.
	head func(line []byte) (version string)
	// supported reports whether a harness version string is one this adapter
	// was written for.
	supported func(version string) bool
}

func adapterFor(harness string) (*adapter, error) {
	switch harness {
	case "claude":
		return claudeAdapter, nil
	case "codex":
		return codexAdapter, nil
	case "qwen":
		return qwenAdapter, nil
	case "opencode":
		return opencodeAdapter, nil
	case "antigravity":
		return antigravityAdapter, nil
	case "pi":
		return piAdapter, nil
	}
	return nil, ErrHarness
}

// majorVersion returns the leading integer of a dotted version, or -1.
func majorVersion(v string) int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	head, _, _ := strings.Cut(v, ".")
	n, err := strconv.Atoi(head)
	if err != nil || n < 0 {
		return -1
	}
	return n
}

// textOf extracts text from a content value that is a string or an array of
// blocks with a text field of one of the given block types.
func textOf(content json.RawMessage, blockTypes ...string) (string, bool) {
	var s string
	if json.Unmarshal(content, &s) == nil {
		return s, true
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return "", false
	}
	var parts []string
	for _, b := range blocks {
		for _, want := range blockTypes {
			if b.Type == want {
				parts = append(parts, b.Text)
			}
		}
	}
	return strings.Join(parts, "\n"), true
}

// maxStructuredBytes bounds the JSON a tool call or result may have for the
// structured redaction path. Larger payloads are not decoded at all: a tool
// call is shown in at most 512 bytes, so decoding megabytes to show a prefix
// is cost without benefit.
const maxStructuredBytes = 64 << 10

// redactJSONValue redacts every string leaf of a decoded JSON value, and the
// whole value of any string stored under a credential-looking key.
func redactJSONValue(v any, key string) any {
	switch x := v.(type) {
	case string:
		if key != "" && redact.IsSensitiveName(key) {
			return redact.Redacted
		}
		return redact.Text(x)
	case map[string]any:
		for k, e := range x {
			x[k] = redactJSONValue(e, k)
		}
		return x
	case []any:
		for i, e := range x {
			x[i] = redactJSONValue(e, key)
		}
		return x
	}
	return v
}

// redactedJSON decodes a JSON document, redacts it leaf by leaf, and renders
// it compactly. Redacting the decoded strings matters: in the encoded form a
// quote inside a value is spelled \" and no text pattern sees through that.
// ok is false when the input is too large or is not JSON.
func redactedJSON(raw []byte) (string, bool) {
	if len(raw) > maxStructuredBytes {
		return "", false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil || dec.More() {
		return "", false
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if enc.Encode(redactJSONValue(v, "")) != nil {
		return "", false
	}
	return strings.TrimSpace(out.String()), true
}

// toolText prepares text that may itself be a JSON document, such as tool
// arguments or an encoded tool result. A document is redacted structurally;
// anything else is returned unchanged for the text patterns in finalize.
func toolText(s string) string {
	t := strings.TrimSpace(s)
	if len(t) > 1 && (t[0] == '{' || t[0] == '[') {
		if out, ok := redactedJSON([]byte(t)); ok {
			return out
		}
	}
	return s
}

// callText renders one tool call. arguments is either a JSON object or array,
// or a JSON string that holds text (often a JSON document).
func callText(name string, arguments json.RawMessage) string {
	if len(arguments) > maxStructuredBytes {
		return name + " [arguments omitted: " + strconv.Itoa(len(arguments)) + " bytes]"
	}
	var s string
	if json.Unmarshal(arguments, &s) == nil {
		return name + " " + toolText(s)
	}
	if out, ok := redactedJSON(arguments); ok {
		return name + " " + out
	}
	return name
}
