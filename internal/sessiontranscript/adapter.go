package sessiontranscript

import (
	"encoding/json"
	"strconv"
	"strings"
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

func compactJSON(raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return ""
	}
	out, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(out)
}
