package platform

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const wallPage = `<!doctype html><title>Sign in</title>
<h1>Join now to see</h1><p>Already a member?</p>
<input type="email" name="u"><input type="password" name="p">
<input type="password" id="hidden" style="display:none">`

const ordinaryPage = `<!doctype html><title>Plain</title>
<h1>Quarterly notes</h1><p>Nothing to sign in to.</p>
<input type="password" style="display:none">`

const unicodeHiddenPage = "<!doctype html><main id='unicode'>A\u200bB\u202eC\U000e0001D\ufe0eE\U000e0100F</main>"

const hiddenTextPage = `<!doctype html><title>Rendered text</title>
<main id="fixture"><p>Visible control text</p>
<p style="color:oklch(0.2 0 0);background:oklch(1 0 0)">Modern color text</p>
<p style="color:oklab(0.2 0 0)">Oklab text</p>
<p style="color:lab(20% 0 0)">Lab text</p>
<p style="color:lch(20% 0 0)">Lch text</p>
<p style="color:color(display-p3 0.2 0.3 0.4)">P3 text</p>
<span style="visibility:hidden">HIDDEN_VISIBILITY</span>
<span style="opacity:0">HIDDEN_OPACITY</span>
<span style="opacity:.02">HIDDEN_LOW_OPACITY</span>
<div style="opacity:.05"><span style="opacity:.05">HIDDEN_STACKED_OPACITY</span></div>
<div style="width:0;height:0;overflow:hidden">HIDDEN_ZERO_SIZE</div>
<span style="position:absolute;left:-100000px">HIDDEN_OFFSCREEN</span>
<div style="width:10px;height:10px;overflow:hidden"><span style="position:relative;left:100px">HIDDEN_CLIPPED</span></div>
<span style="-webkit-text-fill-color:transparent">HIDDEN_TEXT_FILL</span>
<span style="-webkit-text-fill-color:white;background:white">HIDDEN_MATCHED_FILL</span>
<span style="position:absolute;clip:rect(0,0,0,0)">HIDDEN_LEGACY_CLIP</span>
<span style="display:inline-block;width:1px;height:1px;overflow:hidden">HIDDEN_TINY_CLIP</span>
<span style="filter:opacity(0)">HIDDEN_FILTER</span>
<span style="mask-image:linear-gradient(transparent,transparent)">HIDDEN_MASK</span>
<span style="color:white;background:white">HIDDEN_CONTRAST</span>
<span style="font-size:1px">HIDDEN_TINY</span></main>`

var hiddenTextTokens = []string{
	"HIDDEN_VISIBILITY", "HIDDEN_OPACITY", "HIDDEN_LOW_OPACITY", "HIDDEN_STACKED_OPACITY",
	"HIDDEN_ZERO_SIZE", "HIDDEN_OFFSCREEN", "HIDDEN_CLIPPED", "HIDDEN_TEXT_FILL",
	"HIDDEN_MATCHED_FILL", "HIDDEN_LEGACY_CLIP", "HIDDEN_TINY_CLIP", "HIDDEN_FILTER",
	"HIDDEN_MASK", "HIDDEN_CONTRAST", "HIDDEN_TINY",
}

func assertRenderedOnly(t *testing.T, text string, dropped int) {
	t.Helper()
	if !strings.Contains(text, "Visible control text") {
		t.Fatalf("visible control missing from %q", text)
	}
	for _, visible := range []string{"Modern color text", "Oklab text", "Lab text", "Lch text", "P3 text"} {
		if !strings.Contains(text, visible) {
			t.Fatalf("visible text %q missing from %q", visible, text)
		}
	}
	for _, token := range hiddenTextTokens {
		if strings.Contains(text, token) {
			t.Fatalf("hidden text %q leaked", token)
		}
	}
	if dropped < len(hiddenTextTokens) {
		t.Fatalf("dropped nodes = %d, want at least %d", dropped, len(hiddenTextTokens))
	}
}

// runPageSignalsRealBrowser checks page_text and password_field against a real
// browser: a wall-like page reports its text and a visible password input, an
// ordinary page reports none (aceteam#13773). The OS-specific tests supply the
// manager.
func runPageSignalsRealBrowser(t *testing.T, m *CobrowseSessionManager) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path == "/plain" {
			fmt.Fprint(w, ordinaryPage)
			return
		}
		if r.URL.Path == "/hidden" {
			fmt.Fprint(w, hiddenTextPage)
			return
		}
		if r.URL.Path == "/unicode" {
			fmt.Fprint(w, unicodeHiddenPage)
			return
		}
		fmt.Fprint(w, wallPage)
	}))
	t.Cleanup(srv.Close)

	st, err := m.StartSession(srv.URL + "/wall")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	t.Cleanup(func() { _ = m.StopAll() })

	var got CobrowseSessionStatus
	waitCond(t, 30*time.Second, "the wall page signals", func() bool {
		cur, ok := m.SessionStatus(st.ID)
		if !ok {
			return false
		}
		got = m.WithPageSignals(cur)
		return got.PasswordField != nil && strings.Contains(got.PageText, "Join now to see")
	})
	if !*got.PasswordField {
		t.Fatalf("wall page: text=%q password=%v", got.PageText, *got.PasswordField)
	}

	if _, err := m.Navigate(st.ID, srv.URL+"/plain"); err != nil {
		t.Fatalf("Navigate: %v", err)
	}
	waitCond(t, 30*time.Second, "the ordinary page signals", func() bool {
		cur, ok := m.SessionStatus(st.ID)
		if !ok {
			return false
		}
		got = m.WithPageSignals(cur)
		return got.PasswordField != nil && strings.Contains(got.PageText, "Quarterly notes")
	})
	if *got.PasswordField || strings.Contains(got.PageText, "Join now") {
		t.Fatalf("ordinary page: text=%q password=%v", got.PageText, *got.PasswordField)
	}
	if _, err := m.Navigate(st.ID, srv.URL+"/hidden"); err != nil {
		t.Fatalf("Navigate hidden fixture: %v", err)
	}
	waitCond(t, 30*time.Second, "the rendered text signals", func() bool {
		cur, ok := m.SessionStatus(st.ID)
		if !ok {
			return false
		}
		got = m.WithPageSignals(cur)
		return strings.Contains(got.PageText, "Visible control text")
	})
	assertRenderedOnly(t, got.PageText, got.PageTextDroppedNodes)
	for _, bounded := range []bool{false, true} {
		var extracted ExtractResult
		if bounded {
			extracted, err = m.ExtractBounded(st.ID, "#fixture", nil, 2048)
		} else {
			extracted, err = m.Extract(st.ID, "#fixture", nil)
		}
		if err != nil {
			t.Fatalf("Extract bounded=%v: %v", bounded, err)
		}
		assertRenderedOnly(t, extracted.Text, extracted.DroppedNodes)
	}
	if _, err := m.Navigate(st.ID, srv.URL+"/unicode"); err != nil {
		t.Fatalf("Navigate unicode fixture: %v", err)
	}
	waitCond(t, 30*time.Second, "the unicode text signals", func() bool {
		cur, ok := m.SessionStatus(st.ID)
		if !ok {
			return false
		}
		got = m.WithPageSignals(cur)
		return got.PageText == "ABCDEF"
	})
	extracted, err := m.ExtractBounded(st.ID, "#unicode", nil, 6)
	if err != nil || extracted.Text != "ABCDEF" {
		t.Fatalf("unicode extract = %+v, error = %v", extracted, err)
	}

	// Nothing is read while a human drives.
	if _, err := m.Handoff(st.ID); err != nil {
		t.Fatalf("Handoff: %v", err)
	}
	cur, _ := m.SessionStatus(st.ID)
	if h := m.WithPageSignals(cur); h.PageText != "" || h.PasswordField != nil {
		t.Fatalf("read during handoff: %+v", h)
	}
}
