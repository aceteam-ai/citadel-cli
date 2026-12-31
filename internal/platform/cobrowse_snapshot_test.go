package platform

import (
	"errors"
	"strings"
	"testing"
)

func snapshotValue(nodes ...any) map[string]any {
	return map[string]any{"nodes": nodes, "dropped_nodes": 2, "truncated": false}
}

func TestSnapshotReadsIsolatedWorldAndRefusesHandoff(t *testing.T) {
	m, st, fake := startSessionOnFakeCDP(t)
	defer m.StopAll()
	if st.Snapshot != SnapshotV1 {
		t.Fatalf("status does not advertise snapshot: %+v", st)
	}
	fake.evaluateValue = func(string) any {
		return snapshotValue(map[string]any{"role": "button", "name": "Save", "value": "FIELD-SECRET"})
	}
	got, err := m.Snapshot(st.ID)
	if err != nil || len(got.Nodes) != 1 || got.Nodes[0].Name != "Save" || got.DroppedNodes != 2 {
		t.Fatalf("snapshot = %+v, %v", got, err)
	}
	isolated := false
	for _, call := range fake.callsFor("Runtime.evaluate") {
		if expr, _ := call.Params["expression"].(string); strings.Contains(expr, "perceivable") {
			isolated = call.Params["contextId"] == float64(7)
		}
	}
	if !isolated {
		t.Fatal("snapshot was not read in the isolated world")
	}
	for _, method := range []string{"Input.dispatchMouseEvent", "Input.dispatchKeyEvent", "Input.insertText"} {
		if len(fake.callsFor(method)) != 0 {
			t.Fatalf("a read sent %s", method)
		}
	}
	if _, err := m.Handoff(st.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Snapshot(st.ID); !errors.Is(err, ErrHandedOff) {
		t.Fatalf("handoff was ignored: %v", err)
	}
}

// A human who takes over while the page is being read gets the page to
// themselves: what was read is discarded.
func TestSnapshotDiscardsReadOnMidReadHandoff(t *testing.T) {
	m, st, fake := startSessionOnFakeCDP(t)
	defer m.StopAll()
	fake.evaluateValue = func(expr string) any {
		if strings.Contains(expr, "perceivable") {
			if _, err := m.Handoff(st.ID); err != nil {
				t.Error(err)
			}
		}
		return snapshotValue(map[string]any{"role": "text", "name": "private"})
	}
	if got, err := m.Snapshot(st.ID); !errors.Is(err, ErrHandedOff) || len(got.Nodes) != 0 {
		t.Fatalf("mid-read handoff returned %+v, %v", got, err)
	}
}

func TestDecodePageNodesBounds(t *testing.T) {
	var many []any
	for i := 0; i < MaxSnapshotNodes+5; i++ {
		many = append(many, map[string]any{"role": "text", "name": strings.Repeat("é", maxPageNodeName+50)})
	}
	got, err := decodePageNodes(snapshotValue(many...), MaxSnapshotNodes)
	if err != nil || len(got.Nodes) != MaxSnapshotNodes || !got.Truncated || len([]rune(got.Nodes[0].Name)) != maxPageNodeName {
		t.Fatalf("unbounded: %d nodes, truncated=%v, err=%v", len(got.Nodes), got.Truncated, err)
	}
	// Tag characters, bidi controls and variation selectors render as nothing.
	got, err = decodePageNodes(snapshotValue(map[string]any{"role": "text", "name": "a\U000E0041\u202E\U000E0101\u200Bb"}), 1)
	if err != nil || got.Nodes[0].Name != "ab" {
		t.Fatalf("invisible characters kept: %q, %v", got.Nodes[0].Name, err)
	}
	if _, err := decodePageNodes(map[string]any{"error": "not_web_page"}, 1); !errors.Is(err, ErrNotWebPage) {
		t.Fatalf("err = %v", err)
	}
	if _, err := decodePageNodes(nil, 1); err == nil {
		t.Fatal("an empty read was accepted")
	}
}
