package localcobrowse

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

const editFixturePage = `<!doctype html><title>Synthetic</title><h1 id="t">Edit page</h1>
<input id="name" type="text" name="name" value="old" aria-label="Name">
<textarea id="bio" name="bio">old bio</textarea>
<div id="ce" contenteditable="true">old ce</div>
<button id="send" type="button">Expand menu</button>
<input id="pw" type="password" name="pw" value="pw">
<input id="hidden" type="text" name="hidden" value="h" style="display:none">
<div id="m-name"></div><div id="m-bio"></div><div id="m-ce"></div>
<script>
function mirror(id){ var e = document.getElementById(id), m = document.getElementById("m-" + id);
  e.addEventListener("input", function(){ m.textContent = e.isContentEditable ? e.innerText : e.value; }); }
["name", "bio", "ce"].forEach(mirror);
</script>`

// TestRealBrowserLocalEditSelectorAndModifiers runs the S11 policy in local mode
// against a real browser: a selector and clear replace an input and a
// contenteditable, Ctrl+A then type replaces the selection, Shift+Enter in a
// textarea asks, Ctrl+Backspace outside a field asks, and hidden, password and
// disallowed chords are refused before reaching the page.
func TestRealBrowserLocalEditSelectorAndModifiers(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("set CITADEL_COBROWSE_BROWSER_IT=1 (or CITADEL_REAL_BROWSER_TESTS=1) to run the real-browser local edit test")
	}
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, editFixturePage)
	}))
	defer page.Close()

	m := platform.NewCobrowseSessionManager(filepath.Join(t.TempDir(), "sessions"), 1)
	m.SetLaunchOptions(platform.LaunchOptions{Quiet: true})
	defer m.StopAll()
	svc := New(Config{Browser: m, URLPolicy: allowAll})
	defer svc.Close()

	st, err := svc.Start(ctx, page.URL+"/", "edit", "")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	id := st.SessionID
	if err := svc.ApproveDomain(id, RegistrableDomain(page.URL+"/"), 0); err != nil {
		t.Fatal(err)
	}
	text := func(sel string) string {
		t.Helper()
		res, err := svc.Extract(ctx, id, sel, nil, 200, "read")
		if err != nil {
			t.Fatalf("extract %s: %v", sel, err)
		}
		return res.Text
	}
	deadline := time.Now().Add(20 * time.Second)
	for text("#t") != "Edit page" {
		if time.Now().After(deadline) {
			t.Fatalf("page never loaded, title = %q", text("#t"))
		}
		time.Sleep(250 * time.Millisecond)
	}

	if _, err := svc.TypeWith(ctx, id, "fresh", "#name", true, "fill"); err != nil {
		t.Fatalf("selector+clear: %v", err)
	}
	if got := text("#m-name"); got != "fresh" {
		t.Fatalf("input value = %q", got)
	}
	if _, err := svc.TypeWith(ctx, id, "", "#name", true, "clear"); err != nil {
		t.Fatalf("clear to empty: %v", err)
	}
	if got := text("#m-name"); got != "" {
		t.Fatalf("cleared input value = %q", got)
	}
	if _, err := svc.TypeWith(ctx, id, "new ce", "#ce", true, "fill"); err != nil {
		t.Fatalf("contenteditable selector+clear: %v", err)
	}
	if got := text("#m-ce"); got != "new ce" {
		t.Fatalf("contenteditable text = %q", got)
	}
	if _, err := svc.TypeWith(ctx, id, "new bio", "#bio", true, "fill"); err != nil {
		t.Fatalf("textarea selector+clear: %v", err)
	}
	if got := text("#m-bio"); got != "new bio" {
		t.Fatalf("textarea value = %q", got)
	}

	// Ctrl+A selects the whole field, so the next focused type replaces it.
	if _, err := svc.TypeWith(ctx, id, "discard", "#name", true, "fill"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.KeyWith(ctx, id, "a", platform.ModCtrl, "select all"); err != nil {
		t.Fatalf("Ctrl+A: %v", err)
	}
	if _, err := svc.TypeWith(ctx, id, "replaced", "", false, "replace"); err != nil {
		t.Fatalf("type after Ctrl+A: %v", err)
	}
	if got := text("#m-name"); got != "replaced" {
		t.Fatalf("value after Ctrl+A then type = %q", got)
	}

	if _, err := svc.Click(ctx, id, "#bio", nil, nil, "focus"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.KeyWith(ctx, id, "Enter", platform.ModShift, "newline"); !errors.Is(err, ErrCommitApprovalRequired) {
		t.Fatalf("Shift+Enter in a textarea must ask: %v", err)
	}
	if err := svc.DenyCommit(id, pendingView(t, svc, id).ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Click(ctx, id, "#send", nil, nil, "focus"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.KeyWith(ctx, id, "Backspace", platform.ModCtrl, "delete"); !errors.Is(err, ErrCommitApprovalRequired) {
		t.Fatalf("Ctrl+Backspace outside a field must ask: %v", err)
	}
	if err := svc.DenyCommit(id, pendingView(t, svc, id).ID); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.TypeWith(ctx, id, "x", "#hidden", false, "fill"); !errors.Is(err, ErrTypeTargetRefused) {
		t.Fatalf("hidden target: %v", err)
	}
	if _, err := svc.TypeWith(ctx, id, "x", "#pw", true, "fill"); !errors.Is(err, ErrTypeTargetRefused) {
		t.Fatalf("password target: %v", err)
	}
	if got := text("#m-name"); got != "replaced" {
		t.Fatalf("a refused password write touched the focused field: %q", got)
	}
	if _, err := svc.Click(ctx, id, "#pw", nil, nil, "focus"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.TypeWith(ctx, id, "", "", true, "clear"); !errors.Is(err, ErrTypeTargetRefused) {
		t.Fatalf("clear a focused password field: %v", err)
	}
	if _, err := svc.KeyWith(ctx, id, "a", platform.ModAlt, "menu"); !errors.Is(err, platform.ErrKeyChordNotAllowed) {
		t.Fatalf("Alt chord: %v", err)
	}
}
