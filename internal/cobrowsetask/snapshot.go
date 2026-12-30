package cobrowsetask

import (
	"encoding/json"
	"strings"
	"unicode"
)

// MaxSnapshotBytes is an approximate 8k-token ceiling for one model step.
// The actual serialized JSON length is checked because escaping expands text.
const MaxSnapshotBytes = 32 << 10

// Link describes a visible page link. Chrome is set by the browser collector
// for repeated navigation furniture, which is omitted from model context.
type Link struct {
	Text   string `json:"text"`
	Href   string `json:"href"`
	Chrome bool   `json:"-"`
}

// Field exposes only a form control's label and type, never its value.
type Field struct {
	Label string `json:"label"`
	Type  string `json:"type"`
}

// Snapshot is the page data sent to the local model. It is untrusted page
// content and is never interpreted as an instruction by the node.
type Snapshot struct {
	URL    string  `json:"url"`
	Title  string  `json:"title"`
	Text   string  `json:"text"`
	Links  []Link  `json:"links"`
	Fields []Field `json:"fields"`
}

// CompactSnapshot deduplicates links, omits page chrome and field values, and
// enforces a cap on the exact serialized payload sent to inference.
func CompactSnapshot(source Snapshot) Snapshot {
	out := Snapshot{
		URL:    cleanText(source.URL, 2048),
		Title:  cleanText(source.Title, 512),
		Text:   cleanText(source.Text, 24000),
		Links:  []Link{},
		Fields: []Field{},
	}
	text := []rune(out.Text)
	for snapshotSize(out) > MaxSnapshotBytes && len(text) > 0 {
		text = text[:len(text)/2]
		out.Text = string(text)
	}
	seenLinks := make(map[string]struct{})
	for _, link := range source.Links {
		if link.Chrome || len(out.Links) >= 128 {
			continue
		}
		link.Text = cleanText(link.Text, 160)
		link.Href = cleanText(link.Href, 2048)
		if link.Text == "" || link.Href == "" {
			continue
		}
		key := link.Text + "\x00" + link.Href
		if _, duplicate := seenLinks[key]; duplicate {
			continue
		}
		seenLinks[key] = struct{}{}
		link.Chrome = false
		out.Links = append(out.Links, link)
		if snapshotSize(out) > MaxSnapshotBytes {
			out.Links = out.Links[:len(out.Links)-1]
			break
		}
	}
	seenFields := make(map[string]struct{})
	for _, field := range source.Fields {
		if len(out.Fields) >= 64 {
			break
		}
		field.Label = cleanText(field.Label, 160)
		field.Type = strings.ToLower(cleanText(field.Type, 32))
		if field.Label == "" || field.Type == "" || field.Type == "password" {
			continue
		}
		key := field.Label + "\x00" + field.Type
		if _, duplicate := seenFields[key]; duplicate {
			continue
		}
		seenFields[key] = struct{}{}
		out.Fields = append(out.Fields, field)
		if snapshotSize(out) > MaxSnapshotBytes {
			out.Fields = out.Fields[:len(out.Fields)-1]
			break
		}
	}
	return out
}

func snapshotSize(snapshot Snapshot) int {
	raw, _ := json.Marshal(snapshot)
	return len(raw)
}

func cleanText(raw string, limit int) string {
	var out strings.Builder
	space := false
	count := 0
	scanned := 0
	for _, r := range raw {
		scanned++
		if count >= limit || scanned > limit*8+4096 {
			break
		}
		if unicode.IsSpace(r) {
			space = out.Len() > 0
			continue
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		if space {
			out.WriteByte(' ')
			space = false
		}
		out.WriteRune(r)
		count++
	}
	return out.String()
}
