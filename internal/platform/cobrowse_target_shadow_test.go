package platform

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// shadowProbeFixtureJS is a small fake DOM that runs the real targetProbeScript
// under Node for the shadow-DOM click cases. It models the reads the probe
// makes for a click outside any form: selector lookup, hit testing into open
// shadow roots, slots, closest and labels. A closed root is modelled the way
// page script sees it: the host's shadowRoot is null and the slotted child's
// assignedSlot is null.
const shadowProbeFixtureJS = `
function matchOne(el, sel) {
  var m = sel.trim().match(/^([a-zA-Z][\w-]*)?((?:\[[^\]]*\])*)$/);
  if (!m || (!m[1] && !m[2])) return false;
  if (m[1] && el.localName !== m[1].toLowerCase()) return false;
  var attrs = m[2] ? m[2].match(/\[[^\]]*\]/g) : [];
  for (var i = 0; i < attrs.length; i++) {
    var body = attrs[i].slice(1, -1), eq = body.indexOf("=");
    if (eq < 0) { if (!el.hasAttribute(body)) return false; }
    else if (el.getAttribute(body.slice(0, eq)) !== body.slice(eq + 1).replace(/^["']|["']$/g, "")) return false;
  }
  return true;
}
class Element {
  constructor(tag, opts) {
    opts = opts || {};
    this.localName = tag;
    this.tagName = tag.toUpperCase();
    this.nodeType = 1;
    this.attrs = Object.assign({}, opts.attrs || {});
    this.id = this.attrs.id || "";
    this.type = this.attrs.type || "";
    this.textContent = this.innerText = opts.text || "";
    this.children = [];
    this.parentElement = null;
    this.assignedSlot = null;
    this.shadowRoot = null;
    this.labels = [];
    this.isContentEditable = false;
    this._root = null;
    this._rect = opts.rect || { x: 0, y: 0, width: 0, height: 0 };
    this._cursor = opts.cursor || "auto";
    (opts.children || []).forEach(function (c) { this.append(c); }, this);
  }
  append(c) { c.parentElement = this; this.children.push(c); return c; }
  get childElementCount() { return this.children.length; }
  getAttribute(n) { return Object.prototype.hasOwnProperty.call(this.attrs, n) ? String(this.attrs[n]) : null; }
  hasAttribute(n) { return Object.prototype.hasOwnProperty.call(this.attrs, n); }
  matches(sel) { var self = this; return String(sel).split(",").some(function (s) { return matchOne(self, s); }); }
  closest(sel) { for (var n = this; n; n = n.parentElement) { if (n.matches(sel)) return n; } return null; }
  contains(o) { for (var n = o; n; n = n.parentElement) { if (n === this) return true; } return false; }
  querySelector() { return null; }
  getRootNode() { var n = this; while (n.parentElement) n = n.parentElement; return n._root || document; }
  getBoundingClientRect() { return this._rect; }
  scrollIntoView() {}
}
class HTMLInputElement extends Element {}
class HTMLLabelElement extends Element {}
class HTMLFormElement extends Element {}
class ShadowRoot {
  constructor(host, children, hit) {
    this.host = host;
    this.nodeType = 11;
    this.activeElement = null;
    this._hit = hit;
    children.forEach(function (c) { c._root = this; }, this);
  }
  elementFromPoint() { return this._hit; }
}
var byID = {};
var document = {
  activeElement: null,
  baseURI: "https://fixture.test/page",
  _hit: null,
  querySelector: function (sel) { return byID[sel.slice(1)] || null; },
  getElementById: function (id) { return byID[id] || null; },
  elementFromPoint: function () { return this._hit; }
};
var location = { href: "https://fixture.test/page" };
var window = { innerWidth: 1000, innerHeight: 800 };
globalThis.document = document;
globalThis.location = location;
globalThis.window = window;
globalThis.Element = Element;
globalThis.HTMLInputElement = HTMLInputElement;
globalThis.HTMLLabelElement = HTMLLabelElement;
globalThis.HTMLFormElement = HTMLFormElement;
globalThis.getComputedStyle = function (e) { return { cursor: e._cursor }; };
globalThis.FormData = function () { this.forEach = function () {}; };
function el(tag, opts) { var e = new Element(tag, opts); if (e.id) byID[e.id] = e; return e; }
var RECT = { x: 10, y: 10, width: 100, height: 20 };
function mount(children) {
  var body = el("body", { children: children });
  var html = el("html", { children: [body] });
  return body;
}
function probe(sel, hit) {
  document._hit = hit;
  globalThis.__citadelProbeHosts = null;
  var out = __probe("click", sel, null, null, "fixture-id");
  var s = globalThis.__citadelProbeHosts;
  out.stashed = s && s.id === "fixture-id" ? s.hosts.map(function (h) { return h.localName; }) : null;
  return out;
}
var results = {};

// Case 2: a selector click on an open host whose centre is a Send button in
// its shadow tree. The click lands on that button.
(function () {
  var send = el("button", { attrs: { type: "button" }, text: "Send", rect: RECT, cursor: "default" });
  var host = el("x-open-send", { attrs: { id: "os" }, rect: RECT });
  host.shadowRoot = new ShadowRoot(host, [send], send);
  mount([host]);
  results.openHostCentre = probe("#os", host);
})();

// Case 1: a light span slotted into a closed root that wraps the slot in a
// link. Page script sees no shadow root and no assigned slot; the computed
// cursor leaks through, so the span looks like a named, actionable fill.
(function () {
  var span = el("span", { attrs: { id: "clspan" }, text: "Read more", rect: RECT, cursor: "pointer" });
  var host = el("x-closed-link", { attrs: { id: "cl" }, children: [span], rect: RECT });
  mount([el("p", { children: [host] })]);
  results.closedSlotted = probe("#clspan", span);
})();

// Control: a light span slotted into an open wrapper. The open host is
// readable, so it is not handed to the CDP check.
(function () {
  var slot = el("slot");
  var wrap = el("div", { children: [slot] });
  var span = el("span", { attrs: { id: "owspan" }, text: "Hello", rect: RECT });
  var host = el("x-open-wrap", { attrs: { id: "ow" }, children: [span], rect: RECT });
  host.shadowRoot = new ShadowRoot(host, [wrap], span);
  span.assignedSlot = slot;
  mount([host]);
  results.openSlotted = probe("#owspan", span);
})();

// A role=button host named "Pay now" inside a form, whose centre is plain
// text in its shadow tree. The host is the control and the form is its form.
(function () {
  var span = el("span", { text: "Continue", rect: RECT });
  var host = el("x-pay", { attrs: { id: "pay", role: "button", "aria-label": "Pay now" }, rect: RECT });
  host.shadowRoot = new ShadowRoot(host, [span], span);
  mount([el("form", { attrs: { method: "post", action: "/pay" }, children: [host] })]);
  results.payHost = probe("#pay", host);
})();

// A shadow-tree button under a light role=button control: both get the
// click, so the inner button alone does not describe it.
(function () {
  var inner = el("button", { attrs: { type: "button" }, text: "Expand", rect: RECT });
  var host = el("x-expand", { attrs: { id: "xe" }, rect: RECT });
  host.shadowRoot = new ShadowRoot(host, [inner], inner);
  mount([el("div", { attrs: { role: "button", "aria-label": "Pay now" }, children: [host] })]);
  results.shadowUnderControl = probe("#xe", host);
})();

process.stdout.write(JSON.stringify(results));
`

type shadowProbeResult struct {
	TargetInfo
	Candidates int      `json:"closed_host_candidates"`
	Stashed    []string `json:"stashed"`
}

func runShadowProbeFixtures(t *testing.T) map[string]shadowProbeResult {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the real-browser job covers the probe")
	}
	path := filepath.Join(t.TempDir(), "probe.js")
	if err := os.WriteFile(path, []byte("const __probe = "+targetProbeScript+";\n"+shadowProbeFixtureJS), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, path)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("node: %v %s", err, errb.String())
	}
	var res map[string]shadowProbeResult
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("probe results: %q %v", out.String(), err)
	}
	return res
}

func TestTargetProbeShadowDOMClicks(t *testing.T) {
	res := runShadowProbeFixtures(t)

	// Node.contains does not cross the shadow root, so the old check kept the
	// host (no name, not actionable: a fill).
	open := res["openHostCentre"]
	if !open.Resolved || open.Tag != "button" || open.Name != "Send" || !open.Actionable {
		t.Fatalf("a selector click on an open host must resolve to the shadow button at its centre: %+v", open)
	}

	// The probe cannot see the closed root itself; it must hand every element
	// on the path that could host one to the CDP check, the host included.
	closed := res["closedSlotted"]
	if closed.Candidates != 4 || strings.Join(closed.Stashed, ",") != "span,x-closed-link,p,body" {
		t.Fatalf("the closed host was not handed to the CDP check: %d %v", closed.Candidates, closed.Stashed)
	}

	// An open host is readable in the page and is not a candidate; its
	// shadow tree's slot is crossed to reach it.
	slotted := res["openSlotted"]
	if !slotted.Resolved || slotted.Tag != "span" || strings.Join(slotted.Stashed, ",") != "span,div,body" || slotted.Candidates != 3 {
		t.Fatalf("an open slotted target listed the wrong candidates: %+v", slotted)
	}

	// Retargeting into the shadow tree must not lose the host control or its
	// form: closest stops at the shadow root, the composed walk does not.
	pay := res["payHost"]
	if !pay.Resolved || pay.Tag != "x-pay" || pay.Name != "Pay now" || !pay.Actionable || !pay.InForm {
		t.Fatalf("the host control and its form were not found from its shadow tree: %+v", pay)
	}
	inner := res["shadowUnderControl"]
	if inner.Resolved || !strings.Contains(inner.Reason, "shadow root") {
		t.Fatalf("a shadow control under a light control must be unresolved: %+v", inner)
	}
}

// shadowCDPCaller answers the probe evaluate with a canned result and the
// closed-root check with canned DOM.describeNode results per element.
type shadowCDPCaller struct {
	calls      []string
	exprs      []string
	candidates int
	props      []any
	roots      map[string][]any
	noArray    bool
	failOn     string
}

func (f *shadowCDPCaller) Call(method string, params map[string]any) (map[string]any, error) {
	f.calls = append(f.calls, method)
	if method == f.failOn {
		return nil, errors.New("synthetic failure")
	}
	switch method {
	case "Page.getFrameTree":
		// A resolved target is bound to the document's loader.
		result := frameTreeResult([]fakeFrame{{ID: "root", URL: "https://shadow.test"}})
		result["frameTree"].(map[string]any)["frame"].(map[string]any)["loaderId"] = "loader"
		return result, nil
	case "Page.createIsolatedWorld":
		return map[string]any{"executionContextId": 17.0}, nil
	case "DOM.getDocument":
		// Page listeners are not modelled here; an unreadable listener set only
		// withholds the safe-link assertion.
		return nil, errors.New("listeners not modelled")
	case "Runtime.evaluate":
		expr, _ := params["expression"].(string)
		f.exprs = append(f.exprs, expr)
		if params["returnByValue"] == true {
			return map[string]any{"result": map[string]any{"value": map[string]any{
				"resolved": true, "page_url": "https://shadow.test/", "tag": "span", "name": "Read more", "actionable": true,
				"target_identity": 1.0, "closed_host_candidates": float64(f.candidates),
			}}}, nil
		}
		if f.noArray {
			return map[string]any{"result": map[string]any{"type": "object", "subtype": "null"}}, nil
		}
		return map[string]any{"result": map[string]any{"type": "object", "subtype": "array", "objectId": "hosts"}}, nil
	case "Runtime.getProperties":
		return map[string]any{"result": f.props}, nil
	case "DOM.describeNode":
		id, _ := params["objectId"].(string)
		node := map[string]any{"nodeName": "X"}
		if r, ok := f.roots[id]; ok {
			node["shadowRoots"] = r
		}
		return map[string]any{"node": node}, nil
	case "Runtime.releaseObjectGroup":
		return map[string]any{}, nil
	}
	panic("unexpected CDP method " + method)
}

func shadowProps(ids ...string) []any {
	out := []any{}
	for i, id := range ids {
		out = append(out, map[string]any{"name": string(rune('0' + i)), "value": map[string]any{"type": "object", "objectId": id}})
	}
	return append(out, map[string]any{"name": "length", "value": map[string]any{"type": "number", "value": float64(len(ids))}})
}

func TestInspectTargetClosedShadowRootIsUnresolved(t *testing.T) {
	ok := func() error { return nil }
	click := TargetProbe{Kind: "click", Selector: "#clspan"}
	closedRoot := []any{map[string]any{"shadowRootType": "closed"}}
	uaRoot := []any{map[string]any{"shadowRootType": "user-agent"}}

	// A closed root on the path: unresolved, whatever the page made it look like.
	f := &shadowCDPCaller{candidates: 2, props: shadowProps("span", "host"), roots: map[string][]any{"host": closedRoot}}
	got, err := inspectTargetOn(f, click, ok)
	if err != nil {
		t.Fatal(err)
	}
	if got.Resolved || !strings.Contains(got.Reason, "closed shadow root") || got.PageURL != "https://shadow.test/" {
		t.Fatalf("a target under a closed shadow root must be unresolved: %+v", got)
	}
	if len(f.exprs) != 2 || !strings.Contains(f.exprs[0], `"`+hostsIDFrom(t, f.exprs[1])+`"`) {
		t.Fatalf("the check must read the hosts the same probe left behind: %v", f.exprs)
	}
	if f.calls[len(f.calls)-1] != "Runtime.releaseObjectGroup" {
		t.Fatalf("the host handles were not released: %v", f.calls)
	}

	// Only the browser's own roots, or none: the probe's reading stands.
	f = &shadowCDPCaller{candidates: 2, props: shadowProps("span", "host"), roots: map[string][]any{"host": uaRoot}}
	if got, err := inspectTargetOn(f, click, ok); err != nil || !got.Resolved || got.Tag != "span" {
		t.Fatalf("no closed root must keep the probe's result: %+v %v", got, err)
	}

	// Nothing to check: no extra CDP calls at all.
	f = &shadowCDPCaller{}
	if got, err := inspectTargetOn(f, click, ok); err != nil || !got.Resolved {
		t.Fatalf("no candidates: %+v %v", got, err)
	}
	for _, c := range f.calls {
		if c == "DOM.describeNode" || c == "Runtime.getProperties" {
			t.Fatalf("a probe with no candidates made a closed-root check: %v", f.calls)
		}
	}

	// Every read the check cannot complete refuses the action.
	for name, f := range map[string]*shadowCDPCaller{
		"hosts missing":   {candidates: 1, noArray: true},
		"count mismatch":  {candidates: 3, props: shadowProps("span", "host")},
		"handle missing":  {candidates: 1, props: []any{map[string]any{"name": "0", "value": map[string]any{"type": "object"}}}},
		"describe fails":  {candidates: 1, props: shadowProps("host"), failOn: "DOM.describeNode"},
		"properties fail": {candidates: 1, props: shadowProps("host"), failOn: "Runtime.getProperties"},
	} {
		if got, err := inspectTargetOn(f, click, ok); err == nil {
			t.Fatalf("%s: an incomplete closed-root check was accepted: %+v", name, got)
		}
	}

	// A fence failure during the check refuses it too.
	f = &shadowCDPCaller{candidates: 2, props: shadowProps("span", "host")}
	fences := 0
	late := func() error {
		fences++
		if fences > 4 {
			return errors.New("driver changed")
		}
		return nil
	}
	if _, err := inspectTargetOn(f, click, late); err == nil {
		t.Fatal("a fence failure during the closed-root check was ignored")
	}
}

// hostsIDFrom pulls the id literal out of the check's read expression.
func hostsIDFrom(t *testing.T, expr string) string {
	t.Helper()
	i := strings.LastIndex(expr, `})("`)
	if i < 0 {
		t.Fatalf("no id in %q", expr)
	}
	rest := expr[i+4:]
	return rest[:strings.Index(rest, `"`)]
}
