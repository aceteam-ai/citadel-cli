package cobrowsetask

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCompactSnapshotDropsChromeDuplicatesAndFieldValues(t *testing.T) {
	snapshot := CompactSnapshot(Snapshot{
		URL:   "https://example.test/list",
		Title: "  People\n Directory  ",
		Text:  "  Ada\t engineer\n\n  Grace  scientist ",
		Links: []Link{
			{Text: "Home", Href: "https://example.test/", Chrome: true},
			{Text: " Ada ", Href: "https://example.test/ada"},
			{Text: "Ada", Href: "https://example.test/ada"},
			{Text: "Grace", Href: "https://example.test/grace"},
		},
		Fields: []Field{
			{Label: "Search", Type: "text"},
			{Label: "Password", Type: "PASSWORD"},
			{Label: "Search", Type: "text"},
		},
	})
	if snapshot.Title != "People Directory" || snapshot.Text != "Ada engineer Grace scientist" {
		t.Fatalf("page text was not compacted: %+v", snapshot)
	}
	if len(snapshot.Links) != 2 || snapshot.Links[0].Text != "Ada" || len(snapshot.Fields) != 1 {
		t.Fatalf("chrome, duplicates, or password fields survived: %+v", snapshot)
	}
	raw, err := json.Marshal(snapshot)
	if err != nil || strings.Contains(string(raw), "Home") || strings.Contains(string(raw), "Password") {
		t.Fatalf("unsafe snapshot: %s, %v", raw, err)
	}
}

func TestCompactSnapshotCapsSerializedBytes(t *testing.T) {
	source := Snapshot{
		URL:    strings.Repeat("\n", 5000) + "https://example.test",
		Title:  strings.Repeat("\\", 10000),
		Text:   strings.Repeat("\"\\", 20000),
		Links:  make([]Link, 500),
		Fields: make([]Field, 500),
	}
	for i := range source.Links {
		source.Links[i] = Link{Text: strings.Repeat("\"", 200), Href: "https://example.test/item"}
	}
	for i := range source.Fields {
		source.Fields[i] = Field{Label: strings.Repeat("\\", 200), Type: "text"}
	}
	got := CompactSnapshot(source)
	raw, err := json.Marshal(got)
	if err != nil || len(raw) > MaxSnapshotBytes || len(got.Links) > 128 || len(got.Fields) > 64 {
		t.Fatalf("snapshot cap failed: %d bytes, %d links, %d fields: %v", len(raw), len(got.Links), len(got.Fields), err)
	}
}
