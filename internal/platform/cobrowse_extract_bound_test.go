// internal/platform/cobrowse_extract_bound_test.go
//
// Bounded extract contract (citadel-cli#2175): the limit is applied inside the
// page, covers text and requested attributes together, and is also available on
// the target-aware read path without losing the password guard.
package platform

import (
	"errors"
	"strings"
	"testing"
)

func TestDecodeExtractValueStripsInvisibleText(t *testing.T) {
	value := "A\u200bB\u202eC\U000e0001D\ufe0eE\U000e0100F\x01G\nH\tI\rJ"
	got, err := decodeExtractValue("#text", map[string]any{"text": value})
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != "ABCDEFG\nH\tI\rJ" {
		t.Fatalf("extracted text = %q", got.Text)
	}
}

func TestCobrowseSessionActions_ExtractBoundedClipsOversizedText(t *testing.T) {
	m, st, f := startSessionOnFakeCDP(t)
	var expr string
	f.mu.Lock()
	f.evaluateValue = func(e string) any {
		expr = e
		// A page would have clipped a much longer innerText to the limit before
		// returning it; the value below is what crosses CDP.
		return map[string]any{"text": "abcd", "attrs": map[string]any{}, "truncated": true}
	}
	f.mu.Unlock()

	got, err := m.ExtractBounded(st.ID, "#long", nil, 4)
	if err != nil {
		t.Fatalf("bounded extract: %v", err)
	}
	if got.Text != "abcd" || !got.Truncated {
		t.Fatalf("bounded text = %q truncated=%v, want %q true", got.Text, got.Truncated, "abcd")
	}
	if !strings.Contains(expr, "var max = 4;") || !strings.Contains(expr, "text.slice(0, remaining)") {
		t.Fatalf("text limit was not applied inside the page: %s", expr)
	}
}

func TestCobrowseSessionActions_ExtractBoundedClipsOversizedAttribute(t *testing.T) {
	m, st, f := startSessionOnFakeCDP(t)
	var expr string
	f.mu.Lock()
	f.evaluateValue = func(e string) any {
		expr = e
		// Both the empty text and the clipped href fit the four-character
		// combined budget the page applied before returning.
		return map[string]any{"text": "", "attrs": map[string]any{"href": "efgh"}, "truncated": true}
	}
	f.mu.Unlock()

	got, err := m.ExtractBounded(st.ID, "#link", []string{"href"}, 4)
	if err != nil {
		t.Fatalf("bounded extract: %v", err)
	}
	if got.Text != "" || got.Attrs["href"] != "efgh" || !got.Truncated {
		t.Fatalf("bounded attribute result = %+v, want empty text, href efgh, truncated", got)
	}
	if !strings.Contains(expr, "var max = 4;") || !strings.Contains(expr, "v.slice(0, remaining)") {
		t.Fatalf("attribute limit was not applied inside the page: %s", expr)
	}
}

func TestCobrowseSessionActions_ExtractTargetBoundedAppliesPageLimit(t *testing.T) {
	f := startFakeCDPServer(t)
	installFixedPortLauncher(t, f.port)
	m := newCobrowseSessionManager(trustedBaseDir(t), 8)
	m.EnableTargetTracking(nil, nil)
	st, err := m.StartSession("")
	if err != nil {
		t.Fatalf("start session: %v", err)
	}
	t.Cleanup(func() { m.Stop(st.ID) })

	var expr string
	seen := make(chan struct{}, 1)
	f.mu.Lock()
	f.evaluateValue = func(e string) any {
		expr = e
		select {
		case seen <- struct{}{}:
		default:
		}
		return map[string]any{"text": "abc", "attrs": map[string]any{"href": "de"}, "truncated": true}
	}
	f.mu.Unlock()

	got, page, err := m.ExtractTargetBounded(st.ID, "1", "#link", []string{"href"}, 5)
	if err != nil {
		t.Fatalf("target-aware bounded extract: %v", err)
	}
	select {
	case <-seen:
	default:
		t.Fatal("bounded extract never evaluated in the page")
	}
	if page.ID != "1" {
		t.Fatalf("extract read page %q, want the pinned target", page.ID)
	}
	if got.Text != "abc" || got.Attrs["href"] != "de" || !got.Truncated {
		t.Fatalf("target-aware bounded result = %+v, want text abc, href de, truncated", got)
	}
	if !strings.Contains(expr, "var max = 5;") || !strings.Contains(expr, "v.slice(0, remaining)") {
		t.Fatalf("target-aware extract did not bound text and attributes in the page: %s", expr)
	}

	f.mu.Lock()
	f.evaluateValue = func(string) any { return map[string]any{"password": true} }
	f.mu.Unlock()
	if _, _, err := m.ExtractTargetBounded(st.ID, "1", "#pw", []string{"value"}, 10); !errors.Is(err, ErrPasswordValue) {
		t.Fatalf("target-aware bounded extract lost the password refusal: %v", err)
	}
}
