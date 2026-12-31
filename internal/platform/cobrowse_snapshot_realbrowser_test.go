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
.line-white::first-line{color:white}.line-paint::first-line{background:black}.line-red::first-line{color:darkred}
.box{position:relative;width:300px;height:40px}.box>*{position:absolute;margin:0;color:white}</style>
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
<div style="visibility:hidden;background:black"><p style="visibility:visible;color:white">HIDDEN-unpainted-parent</p></div>
<div style="background:black;background-clip:text;color:white">HIDDEN-clip-text</div>
<div style="background:black;background-clip:content-box;height:0;padding:30px;color:white"><div style="margin-top:-25px">HIDDEN-clip-content</div></div>
<div class="box" style="height:200px;border-radius:200px;background:black"><p style="left:0;top:0">HIDDEN-round</p></div>
<svg width="0" height="0"><filter id="nothing"><feFlood flood-opacity="0"/></filter></svg>
<div style="filter:url(#nothing)">HIDDEN-url-filter</div>
<div style="perspective:100px"><div style="translate:0 0 200px">HIDDEN-behind-camera</div></div>
<div style="contain:paint;width:0;height:0">HIDDEN-contain-paint</div>
<div style="contain:strict;width:0;height:0">HIDDEN-contain-strict</div>
<div style="contain:content;height:0">HIDDEN-contain-content</div>
<div style="-webkit-text-stroke:12px white">HIDDEN-stroke</div>
<div style="width:0;height:0;border:60px solid transparent;overflow:hidden;font-size:8px">HIDDEN-cut</div>
<div class="box" style="border:20px solid white;background:black"><p style="left:0;top:-19px">HIDDEN-on-border</p></div>
<div style="background:black;box-shadow:inset 0 0 0 200px white;color:white">HIDDEN-inset-shadow</div>
<div class="box" style="width:200px;height:200px;background:black;rotate:45deg"><p style="left:0;top:0;rotate:-45deg;translate:-60px 0">HIDDEN-rotated-corner</p></div>
<div style="background:black;margin-top:60px;width:300px"><p style="position:relative;z-index:-1;color:white">HIDDEN-behind-parent</p></div>
<div style="width:300px"><span style="position:relative;background:black;color:white">Hi<br>A much longer second line here<b style="position:absolute;left:100px;top:0">HIDDEN-gap</b></span></div>
<div style="height:30px"></div>
<div style="text-decoration:line-through white 30px">HIDDEN-struck-out</div>
<div style="outline:40px solid white;outline-offset:-40px">HIDDEN-under-outline</div>
<div style="text-shadow:0 0 4px black,0 0 4px black">HIDDEN-shadow-blob</div>
<div style="letter-spacing:-.4em">HIDDEN-squeezed</div>
<input type="submit" value="HIDDEN-indented" style="text-indent:-9999px">
<div style="background:#036;color:white;border-radius:12px;padding:8px;box-shadow:0 1px 3px gray">Rounded card</div>
<button type="button" style="background:#036;color:white;border:0;border-radius:999px;padding:8px 16px">Pill button</button>
<button type="button" style="background:#036;color:white;border:1px solid #024;border-radius:50%;padding:12px 30px">Oval button</button>
<div style="overflow:hidden;border-radius:8px;border:1px solid gray;padding:8px">Rounded clip</div>
<div style="background:black;color:white;text-shadow:0 1px 2px black">Shadowed text</div>
<div style="letter-spacing:-.05em">illicit till</div>
<div style="writing-mode:vertical-rl">Upright</div>
<table style="background:black;color:white"><tr style="background:#036"><td>Table cell</td></tr></table>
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

// schemePages paint something other than white under text that has no background
// of its own. Each keeps one readable line.
var schemePages = map[string]string{
	"/dark":      `<style>:root{color-scheme:dark}</style><p style="color:#121212">HIDDEN-dark-canvas</p><p>Visible line</p>`,
	"/dark-meta": `<meta name="color-scheme" content="dark"><p style="color:#121212">HIDDEN-dark-meta</p><p style="color:gray">Visible line</p>`,
	"/canvas":    `<style>body{background:black;height:0;margin:0}</style><p style="color:black">HIDDEN-body-canvas</p><p style="color:white">Visible line</p>`,
}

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
			if page, ok := schemePages[r.URL.Path]; ok {
				fmt.Fprint(w, "<!doctype html>"+page)
				return
			}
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
	for _, name := range []string{"On dark", "Pinned note", "Flat layer", "Styled first line", "Rounded card", "Rounded clip", "Shadowed text", "Table cell", "illicit till", "Upright"} {
		findNode(t, got.Nodes, "text", name)
	}
	if n := findNode(t, got.Nodes, "button", "Shadowed sibling"); !strings.HasSuffix(n.Selector, ">:nth-child(2)") {
		t.Errorf("shadowed sibling selector = %q", n.Selector)
	}
	for _, name := range []string{"Modern colors", "Pill button", "Oval button"} {
		findNode(t, got.Nodes, "button", name)
	}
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

	for path := range schemePages {
		if _, err := m.Navigate(id, srv.URL+path); err != nil {
			t.Fatal(err)
		}
		waitCond(t, 30*time.Second, path, func() bool {
			got, err = m.Snapshot(id)
			return err == nil && len(got.Nodes) == 1 && got.Nodes[0].Name == "Visible line"
		})
		assertNothingHidden(t, got)
	}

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
