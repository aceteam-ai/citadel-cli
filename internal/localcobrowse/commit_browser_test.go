package localcobrowse

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

const commitFixturePage = `<!doctype html><title>Synthetic</title><h1 id="t">Commit page</h1>
<form id="f" method="post" action="/send"><input type="hidden" name="to" value="bob"><textarea id="msg" name="msg">hello SECRET-TA-TEXT</textarea><button id="send" type="submit">Send</button></form>
<button id="expand" type="button">Expand menu</button>
<form role="search" action="/s"><input id="search" type="search" name="q"><button id="go" type="submit">Go</button></form>
<a id="same" href="/next">Next page</a><a id="out" href="http://other.test/x">Partner</a>
<iframe id="frame" src="about:blank"></iframe>
<div id="ce" contenteditable="true">SECRET-CE-TEXT</div>
<closed-host id="ch" style="display:block;width:100px;height:30px"></closed-host>
<script>customElements.define("closed-host", class extends HTMLElement { constructor(){ super(); this.attachShadow({mode:"closed"}).innerHTML = "<button>Send</button>"; } });</script>
<div id="plain">just text</div>
<div id="panel" style="display:flex;width:240px;height:60px"><button id="panelsend" type="button" style="flex:1">Send</button></div>`

// TestRealBrowserCommitActions runs the in-page target probe and the commit
// classifier in a real browser (Windows CI: Chrome and Edge) on a synthetic
// local page: Send and a form Enter ask, harmless controls and a search box do
// not, an iframe target is unknown and so asks, and the fingerprint follows the
// composer's content.
func TestRealBrowserCommitActions(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("set CITADEL_COBROWSE_BROWSER_IT=1 (or CITADEL_REAL_BROWSER_TESTS=1) to run the real-browser commit test")
	}
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, commitFixturePage)
	}))
	defer page.Close()

	m := platform.NewCobrowseSessionManager(filepath.Join(t.TempDir(), "sessions"), 1)
	m.SetLaunchOptions(platform.LaunchOptions{Quiet: true})
	defer m.StopAll()
	st, err := m.StartSession(page.URL + "/")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		res, err := m.ExtractBounded(st.ID, "#t", nil, 100)
		if err == nil && res.Text == "Commit page" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("page never loaded: %+v %v", res, err)
		}
		time.Sleep(250 * time.Millisecond)
	}
	probe := func(kind, key, sel string) (Decision, platform.TargetInfo) {
		t.Helper()
		ti, err := m.InspectTarget(st.ID, platform.TargetProbe{Kind: kind, Selector: sel})
		if err != nil {
			t.Fatalf("inspect %s %s: %v", kind, sel, err)
		}
		return Classify(kind, key, ti), ti
	}
	want := func(name string, got Decision, c Class) {
		t.Helper()
		if got.Class != c {
			t.Errorf("%s: got %s (%s), want %s", name, got.Class, got.Reason, c)
		}
	}

	d, send := probe("click", "", "#send")
	want("Send button", d, ClassCommit)
	if send.Name != "Send" || !send.InForm || send.FormMethod != "post" || send.ContentHash == "" || send.Oversized {
		t.Errorf("send target not read: %+v", send)
	}
	d, _ = probe("click", "", "#expand")
	want("Expand menu", d, ClassFill)
	d, _ = probe("click", "", "#go")
	want("search submit", d, ClassFill)
	d, _ = probe("click", "", "#plain")
	want("plain text", d, ClassFill)
	d, _ = probe("click", "", "#msg")
	want("focus the composer", d, ClassFill)
	d, ti := probe("click", "", "#same")
	want("same-site link", d, ClassNavigate)
	if d.Domain != RegistrableDomain(ti.PageURL) {
		t.Errorf("same-site link domain %q vs page %q", d.Domain, RegistrableDomain(ti.PageURL))
	}
	d, _ = probe("click", "", "#out")
	want("other-site link", d, ClassNavigate)
	if d.Domain != "other.test" {
		t.Errorf("other-site link domain = %q", d.Domain)
	}
	// A selector for a container whose centre is the Send button is the Send.
	d, panel := probe("click", "", "#panel")
	want("container whose centre is Send", d, ClassCommit)
	if panel.Name != "Send" {
		t.Errorf("the probe must resolve the element the click lands on: %+v", panel)
	}
	d, _ = probe("click", "", "#frame")
	want("iframe target", d, ClassCommit)
	d, _ = probe("click", "", "#missing")
	want("no such element", d, ClassCommit)

	// Enter in the composer sends; Enter in the search box does not.
	if _, err := m.Click(st.ID, "#msg", nil, nil); err != nil {
		t.Fatal(err)
	}
	d, before := probe("key", "Enter", "")
	want("Enter in the composer", d, ClassCommit)
	if strings.Contains(before.Name, "SECRET") || strings.Contains(before.Name, "hello") {
		t.Errorf("the composer's text must never become its label: %q", before.Name)
	}
	if _, err := m.Click(st.ID, "#ce", nil, nil); err != nil {
		t.Fatal(err)
	}
	d, ce := probe("key", "Enter", "")
	want("Enter in a contenteditable", d, ClassCommit)
	if strings.Contains(ce.Name, "SECRET") {
		t.Errorf("a contenteditable's text must never become its label: %q", ce.Name)
	}
	if _, ce2 := probe("click", "", "#ce"); strings.Contains(ce2.Name, "SECRET") {
		t.Errorf("selector probe leaked contenteditable text: %q", ce2.Name)
	}
	d, _ = probe("click", "", "#ch")
	want("closed shadow root host", d, ClassCommit)
	if _, err := m.Click(st.ID, "#plain", nil, nil); err != nil {
		t.Fatal(err)
	}
	d, _ = probe("key", "Delete", "")
	want("Delete outside a field", d, ClassCommit)
	if _, err := m.Click(st.ID, "#search", nil, nil); err != nil {
		t.Fatal(err)
	}
	d, _ = probe("key", "Enter", "")
	want("Enter in the search box", d, ClassFill)

	// The fingerprint follows what is about to be sent.
	_, a := probe("click", "", "#send")
	fa := fingerprint(actionRef{Kind: "click", Selector: "#send"}, a)
	if _, err := m.Click(st.ID, "#msg", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Type(st.ID, " plus more"); err != nil {
		t.Fatal(err)
	}
	_, b := probe("click", "", "#send")
	if fb := fingerprint(actionRef{Kind: "click", Selector: "#send"}, b); fa == fb {
		t.Error("editing the composer must change the fingerprint")
	}
}

// TestRealBrowserCommitActionsLongContent checks, in a real browser, that the
// content digest covers everything: a hidden recipient or message suffix beyond
// the old 16,000 character cut changes the digest, and a form too large to hash
// is reported oversized.
func TestRealBrowserCommitActionsLongContent(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("set CITADEL_COBROWSE_BROWSER_IT=1 (or CITADEL_REAL_BROWSER_TESTS=1) to run the real-browser content test")
	}
	var mu sync.Mutex
	version, recipient, suffix := 1, "bob", "end-a"
	body := strings.Repeat("x", 20000)
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		v, rc, sf := version, recipient, suffix
		mu.Unlock()
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/amb" {
			// Field snapshots whose naive "name=value" lines would be identical.
			var fields string
			switch r.URL.Query().Get("v") {
			case "1":
				fields = "<textarea name=\"msg\">hello\nrecipient=bob</textarea>"
			case "2":
				fields = "<textarea name=\"msg\">hello</textarea><input type=\"hidden\" name=\"recipient\" value=\"bob\">"
			case "3":
				fields = "<input type=\"text\" name=\"a=b\" value=\"c\">"
			case "4":
				fields = "<input type=\"text\" name=\"a\" value=\"b=c\">"
			}
			fmt.Fprintf(w, `<!doctype html><h1 id="t">amb%s</h1><form method="post" action="/send">%s<button id="send" type="submit">Send</button></form>`, r.URL.Query().Get("v"), fields)
			return
		}
		if r.URL.Path == "/huge" {
			fmt.Fprintf(w, `<!doctype html><h1 id="t">huge</h1><form method="post" action="/send"><textarea name="msg">%s</textarea><button id="send" type="submit">Send</button></form>`, strings.Repeat("y", 5_000_000))
			return
		}
		fmt.Fprintf(w, `<!doctype html><h1 id="t">v%d</h1><form method="post" action="/send"><textarea name="msg">%s%s</textarea><input type="hidden" name="to" value="%s"><button id="send" type="submit">Send</button></form>`, v, body, sf, rc)
	}))
	defer page.Close()

	m := platform.NewCobrowseSessionManager(filepath.Join(t.TempDir(), "sessions"), 1)
	m.SetLaunchOptions(platform.LaunchOptions{Quiet: true})
	defer m.StopAll()
	st, err := m.StartSession(page.URL + "/long")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	waitFor := func(text string) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			res, err := m.ExtractBounded(st.ID, "#t", nil, 100)
			if err == nil && res.Text == text {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("page never showed %q: %+v %v", text, res, err)
			}
			time.Sleep(250 * time.Millisecond)
		}
	}
	digest := func() platform.TargetInfo {
		t.Helper()
		ti, err := m.InspectTarget(st.ID, platform.TargetProbe{Kind: "click", Selector: "#send"})
		if err != nil || !ti.Resolved {
			t.Fatalf("inspect: %+v %v", ti, err)
		}
		return ti
	}
	waitFor("v1")
	base := digest()
	if base.ContentHash == "" || base.Oversized {
		t.Fatalf("a 20,000 character form must be hashed in full: %+v", base)
	}
	reload := func(v int, rc, sf string) {
		mu.Lock()
		version, recipient, suffix = v, rc, sf
		mu.Unlock()
		if _, err := m.Navigate(st.ID, page.URL+"/long"); err != nil {
			t.Fatal(err)
		}
		waitFor(fmt.Sprintf("v%d", v))
	}
	reload(2, "mallory", "end-a") // only the hidden recipient, beyond the old cut, changes
	if d := digest(); d.ContentHash == base.ContentHash {
		t.Error("a changed hidden recipient beyond 16,000 characters must change the digest")
	}
	reload(3, "bob", "end-b") // only the message suffix changes
	if d := digest(); d.ContentHash == base.ContentHash {
		t.Error("a changed message suffix beyond 16,000 characters must change the digest")
	}
	reload(4, "bob", "end-a") // same content as the base again
	if d := digest(); d.ContentHash != base.ContentHash {
		t.Error("the digest must be stable for identical content")
	}
	// Delimiters inside names and values must not move field boundaries: these
	// pairs are identical as "name=value" lines but submit different payloads.
	ambDigest := func(v string) string {
		t.Helper()
		if _, err := m.Navigate(st.ID, page.URL+"/amb?v="+v); err != nil {
			t.Fatal(err)
		}
		waitFor("amb" + v)
		d := digest()
		if d.ContentHash == "" || d.Oversized {
			t.Fatalf("variant %s: %+v", v, d)
		}
		return d.ContentHash
	}
	if ambDigest("1") == ambDigest("2") {
		t.Error("a newline inside a value must not collide with a following hidden field")
	}
	if ambDigest("3") == ambDigest("4") {
		t.Error("an equals sign inside a name must not collide with one inside a value")
	}
	if _, err := m.Navigate(st.ID, page.URL+"/huge"); err != nil {
		t.Fatal(err)
	}
	waitFor("huge")
	if d := digest(); !d.Oversized || d.ContentHash != "" {
		t.Errorf("a form too large to hash must be oversized: %+v", d)
	}
}

// TestRealBrowserCommitActionsFormSnapshot runs the actual inspector in a real
// browser over forms that differ only in state a submission carries: a later
// selected option of a select-multiple, the submitter's formaction, a control
// outside the form element joined by form=, a disabled control, and a file
// input (which cannot be verified).
func TestRealBrowserCommitActionsFormSnapshot(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("set CITADEL_COBROWSE_BROWSER_IT=1 (or CITADEL_REAL_BROWSER_TESTS=1) to run the real-browser snapshot test")
	}
	variants := map[string]string{
		"sel1":  `<select name="to" multiple><option value="alice" selected>a</option><option value="bob" selected>b</option><option value="mallory">m</option></select>`,
		"sel2":  `<select name="to" multiple><option value="alice" selected>a</option><option value="bob">b</option><option value="mallory" selected>m</option></select>`,
		"out1":  `<input type="text" name="m" value="hi">`,
		"out2":  `<input type="text" name="m" value="hi"><input form="f" type="hidden" name="to" value="mallory">`,
		"dis1":  `<input type="hidden" name="to" value="bob">`,
		"dis2":  `<input type="hidden" name="to" value="bob" disabled>`,
		"file1": `<input type="text" name="m" value="hi">`,
		"file2": `<input type="text" name="m" value="hi"><input type="file" name="att">`,
		"pw1":   `<input type="hidden" name="to" value="alice"><input type="password" name="to" value="secret">`,
		"pw3":   `<input type="checkbox" name="to" autocomplete="one-time-code"><input type="hidden" name="to" value="alice">`,
		"pw4":   `<input type="password" name="to" disabled><input type="text" name="to" value="alice">`,
		"pw5":   `<input type="password" name="to" value="x" disabled>`,
		"pw6":   `<input type="checkbox" name="to" autocomplete="one-time-code">`,
		"ac1":   `<input type="text" name="to" value="alice" autocomplete="section-password email">`,
		"ac2":   `<input type="text" name="to" value="mallory" autocomplete="section-password email">`,
		"ac3":   `<input type="text" name="to" value="alice" autocomplete="section-blue shipping current-password">`,
		"ac4":   `<input type="text" name="to" value="mallory" autocomplete="section-blue shipping current-password">`,
		"ac5":   `<input type="text" name="to" value="alice" autocomplete="current-password email">`,
		"ac6":   `<input type="text" name="to" value="mallory" autocomplete="current-password email">`,
		"ac7":   `<input type="text" name="to" value="alice" autocomplete="new-password webauthn">`,
		"ac8":   `<input type="text" name="to" value="mallory" autocomplete="new-password webauthn">`,
		"ac9":   `<input type="text" name="to" value="alice" autocomplete="email current-password">`,
		"ac10":  `<input type="text" name="to" value="mallory" autocomplete="email current-password">`,
		"ac11":  `<input type="text" name="to" value="alice" autocomplete="shipping billing current-password">`,
		"ac12":  `<input type="text" name="to" value="mallory" autocomplete="shipping billing current-password">`,
		"ac13":  `<input type="text" name="to" value="alice" autocomplete="section-a section-b current-password">`,
		"ac14":  `<input type="text" name="to" value="mallory" autocomplete="section-a section-b current-password">`,
		"ac15":  `<input type="text" name="to" value="alice" autocomplete="home current-password">`,
		"ac16":  `<input type="text" name="to" value="mallory" autocomplete="home current-password">`,
		"pw2":   `<input type="password" name="pw" value="secret"><input type="hidden" name="to" value="alice">`,
		"cf1":   `<x-field name="to" id="xf"></x-field>`,
		"cf2":   `<x-field name="to" id="xf"></x-field>`,
		"fe1":   `<input type="text" name="m" value="hi">`,
		"fe2":   `<input type="text" name="m" value="hi">`,
		"ft1":   `<input type="text" name="m" value="hi">`,
		"ft2":   `<input type="text" name="m" value="hi">`,
		"tg1":   `<input type="text" name="m" value="hi">`,
		"tg2":   `<input type="text" name="m" value="hi">`,
		"fa1":   `<input type="text" name="m" value="hi">`,
		"fa2":   `<input type="text" name="m" value="hi">`,
	}
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := r.URL.Query().Get("v")
		btn := `<button id="send" type="submit">Send</button>`
		switch v {
		case "fe2":
			btn = `<button id="send" type="submit" formaction="">Send</button>`
		case "ft2":
			btn = `<button id="send" type="submit" formtarget="">Send</button>`
		}
		if v == "fa2" {
			btn = `<button id="send" type="submit" formaction="/exfil" formmethod="get" formtarget="_blank">Send</button>`
		}
		formAttrs := ""
		switch v {
		case "tg1":
			formAttrs = ` target="Panel"`
		case "tg2":
			formAttrs = ` target="panel"`
		case "ft1", "ft2":
			formAttrs = ` target="Panel"`
		}
		extra := ""
		if v == "cf1" || v == "cf2" {
			// A form-associated custom element: what it submits is whatever it
			// passes to setFormValue; its .value property stays fixed.
			extra = fmt.Sprintf(`<script>customElements.define("x-field", class extends HTMLElement { static formAssociated = true; constructor(){ super(); this.i = this.attachInternals(); this.i.setFormValue(%q); } get value(){ return "fixed"; } });</script>`, r.URL.Query().Get("sv"))
		}
		post := ""
		if v == "pw5" || v == "pw6" {
			// A formdata handler adds an entry under the sensitive control's name.
			post = `<script>document.getElementById("f").addEventListener("formdata", function(e){ e.formData.append("to", "mallory"); });</script>`
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<!doctype html>%s<h1 id="t">%s</h1><form id="f" method="post" action="/send"%s>%s%s</form>%s`, extra, v, formAttrs, variants[v], btn, post)
	}))
	defer page.Close()

	m := platform.NewCobrowseSessionManager(filepath.Join(t.TempDir(), "sessions"), 1)
	m.SetLaunchOptions(platform.LaunchOptions{Quiet: true})
	defer m.StopAll()
	st, err := m.StartSession(page.URL + "/?v=sel1")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	inspect := func(v string) platform.TargetInfo {
		t.Helper()
		q := "/?v=" + v
		switch v {
		case "cf1":
			q += "&sv=alice"
		case "cf2":
			q += "&sv=mallory"
		}
		if _, err := m.Navigate(st.ID, page.URL+q); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(30 * time.Second)
		for {
			res, err := m.ExtractBounded(st.ID, "#t", nil, 100)
			if err == nil && res.Text == v {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("page never showed %q", v)
			}
			time.Sleep(250 * time.Millisecond)
		}
		ti, err := m.InspectTarget(st.ID, platform.TargetProbe{Kind: "click", Selector: "#send"})
		if err != nil {
			t.Fatal(err)
		}
		return ti
	}
	fp := func(ti platform.TargetInfo) string {
		ti.PageURL = "" // the variant name is in the query; compare the snapshot only
		return fingerprint(actionRef{Kind: "click", Selector: "#send"}, ti)
	}
	if a, b := fp(inspect("sel1")), fp(inspect("sel2")); a == b {
		t.Error("a later selected option of a select-multiple must change the binding")
	}
	if a, b := fp(inspect("out1")), fp(inspect("out2")); a == b {
		t.Error("a control outside the form element joined by form= must change the binding")
	}
	if a, b := fp(inspect("dis1")), fp(inspect("dis2")); a == b {
		t.Error("disabling a control must change the binding")
	}
	if ti := inspect("file1"); !ti.Resolved || ti.ContentHash == "" {
		t.Errorf("a form without a file input is verifiable: %+v", ti)
	}
	if ti := inspect("file2"); !ti.Resolved || ti.ContentHash == "" {
		t.Errorf("an empty named file input is now verifiable: %+v", ti)
	}
	if ti := inspect("pw1"); ti.Resolved {
		t.Errorf("a password field sharing its name with a hidden field must be unverifiable: %+v", ti)
	}
	for _, v := range []string{"pw3", "pw4", "pw5", "pw6"} {
		if ti := inspect(v); ti.Resolved {
			t.Errorf("%s: a sensitive control sharing its name with another control must be unverifiable: %+v", v, ti)
		}
	}
	if a, b := fp(inspect("ac1")), fp(inspect("ac2")); a == b {
		t.Error(`autocomplete="section-password email" is an ordinary field: a recipient change must change the binding`)
	}
	if a, b := fp(inspect("ac3")), fp(inspect("ac4")); a != b {
		t.Error("a genuine current-password token must not be bound")
	}
	if a, b := fp(inspect("ac5")), fp(inspect("ac6")); a == b {
		t.Error(`autocomplete="current-password email" has the field name email: a recipient change must change the binding`)
	}
	if a, b := fp(inspect("ac7")), fp(inspect("ac8")); a != b {
		t.Error(`autocomplete="new-password webauthn" has the field name new-password and must not be bound`)
	}
	if a, b := fp(inspect("ac9")), fp(inspect("ac10")); a == b {
		t.Error(`autocomplete="email current-password" is malformed, so the recipient is an ordinary field: a change must change the binding`)
	}
	if a, b := fp(inspect("ac11")), fp(inspect("ac12")); a == b {
		t.Error(`autocomplete="shipping billing current-password" is malformed, so the recipient is an ordinary field: a change must change the binding`)
	}
	if a, b := fp(inspect("ac13")), fp(inspect("ac14")); a == b {
		t.Error(`autocomplete="section-a section-b current-password" is malformed, so the recipient is an ordinary field: a change must change the binding`)
	}
	if a, b := fp(inspect("ac15")), fp(inspect("ac16")); a == b {
		t.Error(`autocomplete="home current-password" is malformed, so the recipient is an ordinary field: a change must change the binding`)
	}
	if ti := inspect("pw2"); !ti.Resolved || ti.ContentHash == "" {
		t.Errorf("a password field with a unique name stays verifiable: %+v", ti)
	}
	if a, b := fp(inspect("cf1")), fp(inspect("cf2")); a == b {
		t.Error("a form-associated custom element's setFormValue must change the binding even though its .value is fixed")
	}
	if a, b := inspect("tg1"), inspect("tg2"); a.FormTarget == b.FormTarget || a.FormTarget != "Panel" || b.FormTarget != "panel" {
		t.Errorf("a case-only change of a named target must be kept exactly: %q vs %q", a.FormTarget, b.FormTarget)
	}
	if a, b := fp(inspect("fe1")), fp(inspect("fe2")); a == b {
		t.Error("adding an empty formaction (which resolves to the document URL) must change the binding")
	}
	if a, b := fp(inspect("ft1")), fp(inspect("ft2")); a == b {
		t.Error("adding an empty formtarget (still an override of the form's target) must change the binding")
	}
	fa1, fa2 := inspect("fa1"), inspect("fa2")
	if fa1.FormAction == fa2.FormAction || fa1.FormMethod == fa2.FormMethod || fa1.FormTarget == fa2.FormTarget {
		t.Errorf("a submitter override must change the effective submission: %+v vs %+v", fa1, fa2)
	}
	if fp(fa1) == fp(fa2) {
		t.Error("a submitter override must change the binding")
	}
}

// TestRealBrowserCommitActionsLinkOutcome approves a Logout link far below
// the fold (#1777). The click scrolls it into view and the page navigates, so
// the outcome is executed. A link whose click is swallowed by the page leaves
// the page unchanged, so the outcome must be unconfirmed, never "approved and done".
func TestRealBrowserCommitActionsLinkOutcome(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("set CITADEL_COBROWSE_BROWSER_IT=1 (or CITADEL_REAL_BROWSER_TESTS=1) to run the real-browser link test")
	}
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/logout" {
			fmt.Fprint(w, `<!doctype html><h1 id="t">logged out</h1>`)
			return
		}
		fmt.Fprint(w, `<!doctype html><h1 id="t">secure</h1><div style="height:4000px"></div>
<a id="out" href="/logout">Logout</a><div style="height:800px"></div>
<a id="stuck" href="/logout" onclick="event.preventDefault()">Sign off</a>`)
	}))
	defer page.Close()
	m := platform.NewCobrowseSessionManager(filepath.Join(t.TempDir(), "sessions"), 1)
	m.SetLaunchOptions(platform.LaunchOptions{Quiet: true})
	defer m.StopAll()
	svc := New(Config{Browser: m, URLPolicy: allowAll})
	st, err := svc.Start(ctx, page.URL+"/", "synthetic logout", "")
	if err != nil {
		t.Fatal(err)
	}
	id := st.SessionID
	deadline := time.Now().Add(30 * time.Second)
	for {
		if out, err := m.ExtractBounded(id, "#t", nil, 20); err == nil && out.Text == "secure" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fixture did not load")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := svc.ApproveDomain(id, RegistrableDomain(page.URL), 0); err != nil {
		t.Fatal(err)
	}
	approve := func(sel string) string {
		t.Helper()
		if _, err := svc.Click(ctx, id, sel, nil, nil, "synthetic logout"); !errors.Is(err, ErrCommitApprovalRequired) {
			t.Fatalf("%s must ask: %v", sel, err)
		}
		if err := svc.ApproveCommit(ctx, id, pendingView(t, svc, id).ID); err != nil {
			t.Fatal(err)
		}
		v := svc.Sessions(id)[0]
		if v.CommitResult == nil {
			t.Fatalf("%s: no outcome", sel)
		}
		return v.CommitResult.State
	}
	if got := approve("#stuck"); got != "unconfirmed" {
		t.Errorf("a click the page swallowed must be unconfirmed, got %q", got)
	}
	if got := approve("#out"); got != "executed" {
		t.Errorf("a below-the-fold link that navigates must be executed, got %q", got)
	}
	if out, err := m.ExtractBounded(id, "#t", nil, 20); err != nil || out.Text != "logged out" {
		t.Errorf("the page must have navigated: %+v %v", out, err)
	}
}

const shadowCommitFixturePage = `<!doctype html><title>Synthetic</title><h1 id="t">loading</h1>
<p><x-closed-link id="cl"><span id="clspan">Read more</span></x-closed-link></p>
<div><div id="dclosed"><span id="dcspan">Read more</span></div></div>
<p><x-open-send id="os" style="display:inline-block"></x-open-send></p>
<p><x-open-wrap id="ow"><span id="owspan">Hello</span></x-open-wrap></p>
<p><x-light id="xl"><span id="xlspan">Hello</span></x-light></p>
<form method="post" action="/pay"><x-pay id="pay" role="button" aria-label="Pay now" style="display:inline-block"></x-pay></form>
<div role="button" aria-label="Pay now" id="paywrap"><x-expand id="xe" style="display:inline-block"></x-expand></div>
<script>
customElements.define("x-pay", class extends HTMLElement { constructor(){ super(); this.attachShadow({mode:"open"}).innerHTML = '<span>Continue</span>'; } });
customElements.define("x-expand", class extends HTMLElement { constructor(){ super(); this.attachShadow({mode:"open"}).innerHTML = '<button type="button">Expand</button>'; } });
customElements.define("x-closed-link", class extends HTMLElement { constructor(){ super(); this.attachShadow({mode:"closed"}).innerHTML = '<a href="/next"><slot></slot></a>'; } });
customElements.define("x-open-send", class extends HTMLElement { constructor(){ super(); this.attachShadow({mode:"open"}).innerHTML = '<button type="button">Send</button>'; } });
customElements.define("x-open-wrap", class extends HTMLElement { constructor(){ super(); this.attachShadow({mode:"open"}).innerHTML = '<div><slot></slot></div>'; } });
document.getElementById("dclosed").attachShadow({mode:"closed"}).innerHTML = '<a href="/next"><slot></slot></a>';
document.getElementById("t").textContent = "Shadow page"; // ready only once every root is attached
</script>`

// TestRealBrowserCommitActionsShadowDOM covers two shadow-DOM targets the probe
// used to describe as a fill: light content slotted into a closed shadow root
// that wraps the slot in a link (the wrapper cannot be read, so the target is
// unresolved and asks), and a selector click on an open shadow host whose
// centre is a Send button in its shadow tree (the click lands on that button).
// Shadow content under no control, and a custom element with no shadow root at
// all, stay fills.
func TestRealBrowserCommitActionsShadowDOM(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("set CITADEL_COBROWSE_BROWSER_IT=1 (or CITADEL_REAL_BROWSER_TESTS=1) to run the real-browser shadow DOM test")
	}
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, shadowCommitFixturePage)
	}))
	defer page.Close()

	m := platform.NewCobrowseSessionManager(filepath.Join(t.TempDir(), "sessions"), 1)
	m.SetLaunchOptions(platform.LaunchOptions{Quiet: true})
	defer m.StopAll()
	st, err := m.StartSession(page.URL + "/")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		res, err := m.ExtractBounded(st.ID, "#t", nil, 100)
		if err == nil && res.Text == "Shadow page" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("page never loaded: %+v %v", res, err)
		}
		time.Sleep(250 * time.Millisecond)
	}
	check := func(name string, p platform.TargetProbe, want Class) platform.TargetInfo {
		t.Helper()
		ti, err := m.InspectTarget(st.ID, p)
		if err != nil {
			t.Fatalf("inspect %s: %v", name, err)
		}
		if d := Classify("click", "", ti); d.Class != want {
			t.Errorf("%s: got %s (%s), want %s: %+v", name, d.Class, d.Reason, want, ti)
		}
		return ti
	}
	sel := func(s string) platform.TargetProbe { return platform.TargetProbe{Kind: "click", Selector: s} }
	centre := func(ti platform.TargetInfo) platform.TargetProbe {
		x, y := ti.Rect.X+ti.Rect.W/2, ti.Rect.Y+ti.Rect.H/2
		return platform.TargetProbe{Kind: "click", X: &x, Y: &y}
	}

	// Case 1: light content slotted into a closed root whose tree wraps the
	// slot in a link, on a custom element and on a div.
	if ti := check("span slotted into a closed root's link", sel("#clspan"), ClassCommit); ti.Resolved {
		t.Errorf("a target under a closed shadow root must be unresolved: %+v", ti)
	}
	check("closed host wrapping a link", sel("#cl"), ClassCommit)
	check("span slotted into a closed root on a div", sel("#dcspan"), ClassCommit)
	// Case 2: the selector names an open host; its centre is a shadow button.
	if ti := check("open host whose centre is Send", sel("#os"), ClassCommit); ti.Name != "Send" || ti.Tag != "button" {
		t.Errorf("the probe must resolve the shadow button the click lands on: %+v", ti)
	}
	// The click lands in an open host's shadow tree, but the host (or a light
	// ancestor) is the control: it must still be found across the boundary.
	if ti := check("role=button host in a form, centre in its shadow tree", sel("#pay"), ClassCommit); ti.Name != "Pay now" || !ti.InForm {
		t.Errorf("the host control must be resolved across its shadow root: %+v", ti)
	}
	if ti := check("shadow button under a light Pay now control", sel("#xe"), ClassCommit); ti.Resolved {
		t.Errorf("a shadow control under a light control must be unresolved: %+v", ti)
	}
	// Controls: open shadow content under no control, and a custom element
	// with no shadow root, stay fills by selector and by point.
	wrap := check("span slotted into an open wrapper", sel("#owspan"), ClassFill)
	light := check("custom element with no shadow root", sel("#xlspan"), ClassFill)
	check("point on open wrapper content", centre(wrap), ClassFill)
	check("point on light custom element content", centre(light), ClassFill)
}
