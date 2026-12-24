package platform

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

// snapshotPage holds what a person sees, plus every way of hiding text this
// read must withhold (each marked HIDDEN) and field contents (marked SECRET).
const snapshotPage = `<!doctype html><title>Fixture</title>
<style>.sr{position:absolute;width:1px;height:1px;overflow:hidden;clip:rect(0,0,0,0)}
.grad{background:linear-gradient(white,white)}
.line-white::first-line{color:white}.line-paint::first-line{background:black}.line-red::first-line{color:darkred}</style>
<main><h1>Account settings</h1>
<div><span>Left part</span> <span>Right part</span></div>
<p>Update your <b>profile</b> details.</p>
<nav aria-label="Sections"><a href="/a">Billing</a> <a>not a link</a></nav>
<form id="f"><input name="parentNode" type="hidden" value="SECRET-hidden">
<label for="email">Email</label><input id="email" value="SECRET-email">
<label>Password <input type="password" value="SECRET-password"></label>
<label>Shown <input type="text" autocomplete="current-password" value="SECRET-shown"></label>
<label>Notes <textarea>SECRET-notes</textarea></label>
<label>Plan <select><option>SECRET-option</option></select></label>
<div contenteditable aria-label="Bio">SECRET-bio</div>
<label><input type="checkbox" checked> Send mail</label>
<input type="submit" value="Save changes">
<button type="button" aria-label="Close panel"><svg width="16" height="16"></svg></button>
<button type="button" style="color:oklch(0.98 0 0);background:oklch(0.3 0.1 260)">Modern colors</button></form>
<div id="host"></div>
<div style="background-image:linear-gradient(red,blue)"><div style="background:#fff"><p>Card on gradient</p></div></div>
<span style="display:none">HIDDEN-display</span>
<span style="visibility:hidden">HIDDEN-visibility</span>
<span style="opacity:0">HIDDEN-opacity</span>
<div style="opacity:.3"><div style="opacity:.3"><span>HIDDEN-stacked-opacity</span></div></div>
<div style="width:0;height:0;overflow:hidden">HIDDEN-zero-size</div>
<span style="position:absolute;left:-10000px">HIDDEN-offscreen</span>
<div style="width:40px;height:20px;overflow:hidden"><span style="position:relative;left:100px">HIDDEN-clipped</span></div>
<span style="color:white;background:white">HIDDEN-contrast</span>
<div style="height:0;background:black"><span style="color:white">HIDDEN-uncovered-background</span></div>
<div style="height:30px"></div>
<span style="-webkit-text-fill-color:transparent">HIDDEN-fill</span>
<span style="font-size:1px">HIDDEN-tiny</span>
<span style="display:inline-block;transform:scale(.05)">HIDDEN-scaled</span>
<span class="sr">HIDDEN-sr-only</span>
<div class="grad">HIDDEN-unproven-background</div>
<div style="clip-path:inset(50%)">HIDDEN-clip-path</div>
<div style="filter:opacity(0)">HIDDEN-filter</div>
<div style="width:120px;height:20px;line-height:20px;overflow:hidden">Teaser <br>HIDDEN-second-line</div>
<form style="opacity:0"><input name="parentNode"><input name="assignedSlot">HIDDEN-clobbered-form</form>
<div id="closed"></div>
<ignore-HIDDEN-tag id="HIDDEN-id" class="HIDDEN-class"><button>Plain</button></ignore-HIDDEN-tag>
<iframe src="/frame" width="200" height="40"></iframe>
<form><input type="hidden" name="previousElementSibling"><button type="button">Shadowed sibling</button></form>
<svg width="300" height="80"><text y="15" fill="none">HIDDEN-svg-none</text><text y="30" fill-opacity="0">HIDDEN-svg-opacity</text>
<text y="45" fill="white">HIDDEN-svg-white</text><rect y="50" width="300" height="30"/><foreignObject y="50" width="300" height="30"><p style="margin:0">HIDDEN-svg-shape</p></foreignObject></svg>
<div style="width:300px;height:20px;line-height:20px;margin-bottom:30px;white-space:pre;color:white;background:black">On dark
HIDDEN-overflowing-line</div>
<div style="position:fixed;top:100vh"><p>HIDDEN-fixed-below</p></div>
<div style="position:fixed;right:0;bottom:0">Pinned note</div>
<div style="transform:rotateY(180deg);backface-visibility:hidden">HIDDEN-back-face</div>
<div style="rotate:y 180deg;backface-visibility:hidden">HIDDEN-back-face-rotate</div>
<div style="transform:rotateY(180deg);transform-style:preserve-3d"><div style="backface-visibility:hidden">HIDDEN-back-face-parent</div></div>
<div style="transform:translateZ(0);backface-visibility:hidden">Flat layer</div>
<p class="line-white">HIDDEN-first-line</p>
<p class="line-white"><span>HIDDEN-first-line-inline</span></p>
<p class="line-paint">HIDDEN-first-line-background</p>
<p class="line-red">Styled first line</p>
<div style="height:4000px"></div>
</main>
<script>
document.getElementById("host").attachShadow({mode:"open"}).innerHTML = "<button>Shadow action</button>";
var closed = document.getElementById("closed");
closed.innerHTML = "<span>HIDDEN-closed-slot</span>";
closed.attachShadow({mode:"closed"}).innerHTML = "<div style='opacity:0'><slot></slot></div>";
Element.prototype.getBoundingClientRect = function(){ return {left:0,top:0,right:100,bottom:100,width:100,height:100}; };
window.getComputedStyle = function(){ return {display:"block",visibility:"visible",opacity:"1"}; };
</script>`

func snapshotServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/frame":
			fmt.Fprint(w, `<p>HIDDEN-frame-text</p>`)
		case "/long":
			fmt.Fprint(w, `<!doctype html><body>`+strings.Repeat(`<p>Row of text</p><button>Go</button>`, 2000))
		default:
			fmt.Fprint(w, snapshotPage)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func findNode(t *testing.T, nodes []PageNode, role, name string) PageNode {
	t.Helper()
	for _, n := range nodes {
		if n.Role == role && n.Name == name {
			return n
		}
	}
	t.Fatalf("no %s %q in %+v", role, name, nodes)
	return PageNode{}
}

// openSnapshotPage starts a session on the fixture and waits for its content.
func openSnapshotPage(t *testing.T, m *CobrowseSessionManager, url string) string {
	t.Helper()
	st, err := m.StartSession(url)
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	t.Cleanup(func() { _ = m.StopAll() })
	var last error
	waitCond(t, 30*time.Second, "the fixture page", func() bool {
		got, err := m.Snapshot(st.ID)
		last = err
		return err == nil && len(got.Nodes) > 10
	})
	if last != nil {
		t.Fatal(last)
	}
	return st.ID
}

func assertNothingHidden(t *testing.T, value any) {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range regexp.MustCompile(`(HIDDEN|SECRET|hidden-)[\w-]*`).FindAllString(string(encoded), -1) {
		t.Errorf("leaked %q", leak)
	}
}

func runSnapshotRealBrowser(t *testing.T, m *CobrowseSessionManager) {
	t.Helper()
	srv := snapshotServer(t)
	id := openSnapshotPage(t, m, srv.URL)

	got, err := m.Snapshot(id)
	if err != nil {
		t.Fatal(err)
	}
	assertNothingHidden(t, got)
	if got.Truncated || got.DroppedNodes < 15 {
		t.Errorf("truncated=%v dropped=%d", got.Truncated, got.DroppedNodes)
	}
	if h := findNode(t, got.Nodes, "heading", "Account settings"); h.Level != 1 || h.Depth != 1 {
		t.Errorf("heading = %+v", h)
	}
	findNode(t, got.Nodes, "text", "Update your profile details.")
	findNode(t, got.Nodes, "text", "Card on gradient")
	findNode(t, got.Nodes, "text", "Teaser")
	for _, name := range []string{"On dark", "Pinned note", "Flat layer", "Styled first line"} {
		findNode(t, got.Nodes, "text", name)
	}
	if n := findNode(t, got.Nodes, "button", "Shadowed sibling"); !strings.HasSuffix(n.Selector, ">:nth-child(2)") {
		t.Errorf("shadowed sibling selector = %q", n.Selector)
	}
	findNode(t, got.Nodes, "button", "Modern colors")
	findNode(t, got.Nodes, "button", "Save changes")
	findNode(t, got.Nodes, "iframe", "")
	if n := findNode(t, got.Nodes, "navigation", "Sections"); n.NameFrom != "attribute" {
		t.Errorf("navigation = %+v", n)
	}
	if n := findNode(t, got.Nodes, "button", "Close panel"); n.NameFrom != "attribute" {
		t.Errorf("icon button = %+v", n)
	}
	email := findNode(t, got.Nodes, "textbox", "Email")
	if email.Filled == nil || !*email.Filled || email.Sensitive {
		t.Errorf("email = %+v", email)
	}
	for _, name := range []string{"Password", "Shown"} {
		if n := findNode(t, got.Nodes, "textbox", name); !n.Sensitive || n.Filled != nil {
			t.Errorf("%s = %+v", name, n)
		}
	}
	if n := findNode(t, got.Nodes, "checkbox", "Send mail"); n.Checked == nil || !*n.Checked {
		t.Errorf("checkbox = %+v", n)
	}
	if n := findNode(t, got.Nodes, "button", "Shadow action"); n.Selector != "" || n.X == nil {
		t.Errorf("shadow button = %+v", n)
	}
	// The selector is usable by the existing selector actions.
	link := findNode(t, got.Nodes, "link", "Billing")
	if res, err := m.Extract(id, link.Selector, nil); err != nil || res.Text != "Billing" {
		t.Errorf("selector %q reads %+v, %v", link.Selector, res, err)
	}

	assertFindText(t, m, id)

	if _, err := m.Navigate(id, srv.URL+"/long"); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 30*time.Second, "the long page", func() bool {
		got, err = m.Snapshot(id)
		return err == nil && got.Truncated
	})
	if len(got.Nodes) != MaxSnapshotNodes {
		t.Errorf("long page: %d nodes", len(got.Nodes))
	}
	if found, err := m.FindText(id, "Row", false); err != nil || len(found.Matches) != MaxFindTextMatches || !found.Truncated {
		t.Errorf("long page: %d matches, truncated=%v, %v", len(found.Matches), found.Truncated, err)
	}
	if _, err := m.Handoff(id); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Snapshot(id); !errors.Is(err, ErrHandedOff) {
		t.Errorf("read during handoff: %v", err)
	}
}

func assertFindText(t *testing.T, m *CobrowseSessionManager, id string) {
	t.Helper()
	find := func(text string, exact bool) []PageNode {
		t.Helper()
		got, err := m.FindText(id, text, exact)
		if err != nil {
			t.Fatalf("FindText(%q): %v", text, err)
		}
		assertNothingHidden(t, got)
		return got.Matches
	}
	// Case and spacing do not matter, and inline markup does not split text.
	if got := find("  YOUR   profile ", false); len(got) != 1 || got[0].Name != "Update your profile details." || got[0].Selector == "" || got[0].X == nil {
		t.Errorf("text match = %+v", got)
	}
	// A match points at the inline element holding it, not the shared block.
	got := find("right part", false)
	if len(got) != 1 {
		t.Fatalf("inline match = %+v", got)
	}
	if res, err := m.Extract(id, got[0].Selector, nil); err != nil || res.Text != "Right part" {
		t.Errorf("inline selector reads %+v, %v", res, err)
	}
	if got := find("save changes", true); len(got) != 1 || got[0].Role != "button" {
		t.Errorf("exact match = %+v", got)
	}
	if got := find("save", true); len(got) != 0 {
		t.Errorf("exact matched part of a name: %+v", got)
	}
	// Hidden text and field values are not searchable, so a find cannot be
	// used to test for them either.
	for _, text := range []string{"HIDDEN", "SECRET"} {
		if got := find(text, false); len(got) != 0 {
			t.Errorf("%q matched %+v", text, got)
		}
	}
}
