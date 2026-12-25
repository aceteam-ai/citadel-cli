package platform

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// FindTextV1 is the status capability value for FindText. A platform must not
// send the find_text action to a node whose session status lacks it.
const FindTextV1 = "find_text_v1"

const (
	// MaxFindTextMatches bounds one FindText result.
	MaxFindTextMatches = 20
	// MaxFindTextRunes bounds the text searched for.
	MaxFindTextRunes = 200
)

// FindTextResult lists the visible elements that match, in reading order.
type FindTextResult struct {
	Matches   []PageNode `json:"matches"`
	Truncated bool       `json:"truncated"`
}

// FindText searches the names and text Snapshot would report, ignoring case and
// spacing, over the whole page rather than the first MaxSnapshotNodes. With
// exact the whole name must match. No match is an empty result, not an error.
// Refusals never repeat the text.
func (m *CobrowseSessionManager) FindText(id, text string, exact bool) (FindTextResult, error) {
	text = cleanNodeText(strings.Join(strings.Fields(text), " "))
	if strings.TrimSpace(text) == "" || utf8.RuneCountInString(text) > MaxFindTextRunes {
		return FindTextResult{}, fmt.Errorf("find_text requires 'text' of 1 to %d visible characters", MaxFindTextRunes)
	}
	value, err := m.readPageNodes(id, map[string]any{
		"nodes": MaxFindTextMatches, "chars": maxSnapshotChars, "find": text, "exact": exact,
	})
	if err != nil {
		return FindTextResult{}, err
	}
	got, err := decodePageNodes(value, MaxFindTextMatches)
	if err != nil {
		return FindTextResult{}, err
	}
	return FindTextResult{Matches: got.Nodes, Truncated: got.Truncated}, nil
}
