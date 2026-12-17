package platform

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// probeFixtureJS is a minimal fake DOM that runs the real targetProbeScript
// under Node. It models only the reads the probe makes for these fixtures:
// composed ancestors across a declarative shadow root, label forwarding, and
// the native-control descendant rules. The real-browser job covers the rest.
const probeFixtureJS = `
function matchSimple(el, sel) {
  sel = sel.trim();
  if (sel === "") return false;
  if (sel === ":disabled") return !!el.disabled;
  if (sel.indexOf(".") >= 0) return false;
  var m = sel.match(/^([a-zA-Z][\w-]*)?((?:\[[^\]]*\])*)$/);
  if (!m) return false;
  var tag = m[1];
  if (tag && el.tagName.toLowerCase() !== tag.toLowerCase()) return false;
  var attrs = m[2] ? m[2].match(/\[[^\]]*\]/g) || [] : [];
  for (var i = 0; i < attrs.length; i++) {
    var body = attrs[i].slice(1, -1), eq = body.indexOf("=");
    if (eq < 0) { if (!Object.prototype.hasOwnProperty.call(el.attrs, body)) return false; }
    else {
      var k = body.slice(0, eq), v = body.slice(eq + 1).replace(/^["']|["']$/g, "");
      if (String(el.attrs[k]) !== v) return false;
    }
  }
  return true;
}
function matchSel(el, sel) {
  sel = String(sel || "");
  var not = sel.match(/^(.*?):not\((.*)\)$/);
  if (not) return matchSel(el, not[1]) && !matchSel(el, not[2]);
  return sel.split(",").some(function (s) { return matchSimple(el, s); });
}
function walk(node, sel, byID) {
  if (!node) return null;
  if (byID ? node.id === byID : (node.nodeType === 1 && matchSel(node, sel))) return node;
  var kids = node.children || [];
  for (var i = 0; i < kids.length; i++) {
    var r = walk(kids[i], sel, byID);
    if (r) return r;
  }
  return null;
}
function query(node, sel) {
  if (sel === "img[alt],svg title") return null;
  if (String(sel).charAt(0) === "#") {
    var roots = node === document ? [document.body] : (node.children || []);
    for (var i = 0; i < roots.length; i++) { var r = walk(roots[i], sel, sel.slice(1)); if (r) return r; }
    return null;
  }
  var roots2 = node === document ? [document.body] : (node.children || []);
  for (var j = 0; j < roots2.length; j++) { var r2 = walk(roots2[j], sel, null); if (r2) return r2; }
  return null;
}
class El {
  constructor(tag, opts) {
    opts = opts || {};
    this.tagName = String(tag).toUpperCase();
    this.nodeType = 1;
    this.attrs = Object.assign({}, opts.attrs || {});
    if (opts.contentEditable) this.attrs.contenteditable = "";
    if (opts.tabindex !== undefined) this.attrs.tabindex = String(opts.tabindex);
    this._type = opts.type || this.attrs.type || "";
    if (this._type && this.attrs.type === undefined) this.attrs.type = this._type;
    this._value = opts.value;
    this.checked = !!opts.checked;
    this.disabled = !!opts.disabled;
    this.isContentEditable = !!opts.contentEditable;
    this.textContent = opts.text || "";
    this.innerText = opts.text || "";
    this.children = [];
    this.parentElement = null;
    this.assignedSlot = null;
    this.shadowRoot = null;
    this._root = null;
    this._control = opts.control || null;
    this._files = opts.files || [];
    // Fixture targets are visible after scrollIntoView, as on the browser page.
    this._rect = opts.rect || { x: 10, y: 10, width: 20, height: 20, top: 10, left: 10, right: 30, bottom: 30 };
    this._cursor = opts.cursor || "";
    this._elements = opts.elements || [];
    this.form = opts.form || null;
    this.id = opts.id || this.attrs.id || "";
    this.name = opts.name || this.attrs.name || "";
    this.href = this.attrs.href ? "https://fixture.test/" + this.attrs.href : undefined;
    this.labels = opts.labels || [];
    for (var i = 0; i < (opts.children || []).length; i++) this.append(opts.children[i]);
  }
  append(c) { c.parentElement = this; c._root = null; this.children.push(c); return c; }
  get type() { return this._type; }
  get value() { return this._value; }
  get childElementCount() { return this.children.length; }
  getAttribute(n) { return Object.prototype.hasOwnProperty.call(this.attrs, n) ? String(this.attrs[n]) : null; }
  hasAttribute(n) { return Object.prototype.hasOwnProperty.call(this.attrs, n); }
  matches(sel) { return matchSel(this, sel); }
  closest(sel) { var n = this; while (n) { if (n.nodeType === 1 && n.matches(sel)) return n; n = n.parentElement; } return null; }
  contains(o) { var n = o; while (n) { if (n === this) return true; n = n.parentElement; } return false; }
  querySelector(sel) { return query(this, sel); }
  getRootNode() { var n = this; while (n.parentElement) n = n.parentElement; return n._root || document; }
  getBoundingClientRect() { return this._rect; }
  scrollIntoView() {}
}
class HTMLInputElement extends El {
  constructor(opts) { super("input", opts); }
}
Object.defineProperty(HTMLInputElement.prototype, "type", { get: function () { return this._type; } });
Object.defineProperty(HTMLInputElement.prototype, "files", { get: function () { return this._files; } });
class HTMLLabelElement extends El {
  constructor(opts) { super("label", opts); }
}
Object.defineProperty(HTMLLabelElement.prototype, "control", { get: function () { return this._control; } });
class HTMLFormElement extends El {
  constructor(opts) { super("form", opts); }
  get elements() { return this._elements; }
}
class ShadowRoot {
  constructor(host, children) {
    this.host = host;
    this.nodeType = 11;
    this.children = children;
    this.activeElement = null;
    this._hit = null;
    // Light-DOM children assigned to a slot stay parented in the light tree;
    // only the shadow tree's own children are detached from a parent.
    for (var i = 0; i < children.length; i++) {
      if (children[i].parentElement !== host) children[i].parentElement = null;
      children[i]._root = this;
    }
  }
  elementFromPoint() { return this._hit; }
  querySelector(sel) { return query(this, sel); }
}
var document = {
  body: new El("body"),
  documentElement: new El("html"),
  baseURI: "https://fixture.test/page",
  activeElement: null,
  _hit: null,
  getElementById: function (id) { return query(this, "#" + id); },
  querySelector: function (sel) { return query(this, sel); },
  elementFromPoint: function () { return this._hit; }
};
var location = { href: "https://fixture.test/page" };
var window = { innerWidth: 1000, innerHeight: 800 };
globalThis.document = document;
globalThis.location = location;
globalThis.window = window;
globalThis.getComputedStyle = function (e) { return { cursor: (e && e._cursor) || "" }; };
globalThis.HTMLInputElement = HTMLInputElement;
globalThis.HTMLLabelElement = HTMLLabelElement;
globalThis.HTMLFormElement = HTMLFormElement;
globalThis.Element = El;
function el(tag, opts) { return new El(tag, opts); }
function input(opts) { return new HTMLInputElement(opts); }
function label(opts) { return new HTMLLabelElement(opts); }
function mount(hit, children) {
  document.body = new El("body", { children: children });
  document.activeElement = null;
  document._hit = hit;
  return hit;
}
function shadowHost(host, children) { host.shadowRoot = new ShadowRoot(host, children); return host; }
function clickAt(hit) { document._hit = hit; return __probe("click", "", 10, 10); }
// A selector click scrolls to the element and clicks its centre, and the probe
// refuses a point outside the viewport (#2169). Fixture elements have no layout,
// so give the target a visible box when it has none, as a real page would.
function clickSel(sel) {
  var target = document.querySelector(sel);
  if (target && !(target._rect && target._rect.width > 0)) {
    target._rect = { x: 10, y: 10, width: 20, height: 20, top: 10, left: 10, right: 30, bottom: 30 };
  }
  return __probe("click", sel, null, null);
}

var results = {};

// A coordinate click on content in a declarative shadow root under a label.
// Chromium forwards the click to the label's control, so this cannot be a fill.
(function () {
  var inner = el("span", { text: "Agree" });
  var host = shadowHost(el("x-host"), [inner]);
  var lab = label({ attrs: { for: "agree" }, children: [host] });
  var agree = input({ attrs: { type: "checkbox", id: "agree" } });
  mount(inner, [lab, agree]);
  results.shadowUnderLabel = clickAt(inner);
})();

// A coordinate click on content in a declarative shadow root under a button.
(function () {
  var inner = el("span", { text: "Go" });
  var host = shadowHost(el("x-host"), [inner]);
  var send = el("button", { type: "submit", children: [host] });
  mount(inner, [send]);
  results.shadowUnderButton = clickAt(inner);
})();

// A light-DOM span slotted into a host that sits under a light-DOM button.
// The span is a real child of the host, so the button contains it and closest
// still reaches the button: the click must resolve as that button.
(function () {
  var slot = el("slot");
  var inner = el("span", { text: "Go" });
  var host = shadowHost(el("x-host"), [slot]);
  host.append(inner);
  inner.assignedSlot = slot;
  var send = el("button", { type: "submit", attrs: { id: "send" }, children: [host] });
  mount(inner, [send]);
  results.slottedUnderLightButton = clickAt(inner);
})();

// A light-DOM span slotted into a slot wrapped by a button inside the shadow
// root. That button does not contain the span, so a click on the span crosses
// a shadow boundary into an actionable ancestor and stays unresolved.
(function () {
  var slot = el("slot");
  var inner = el("span", { text: "Go" });
  var send = el("button", { type: "submit", attrs: { id: "send" }, children: [slot] });
  var host = shadowHost(el("x-host"), [send]);
  host.append(inner);
  inner.assignedSlot = slot;
  mount(inner, [host]);
  results.slottedUnderShadowButton = clickAt(inner);
})();

// An actionable ancestor in the same tree that closest already finds is not a
// shadow-boundary case: the click lands on the element itself and must resolve.
(function () {
  var btn = el("button", { type: "button", attrs: { id: "innerbtn" }, text: "Go" });
  var box = el("div", { attrs: { onclick: "x" }, children: [btn] });
  mount(btn, [box]);
  results.buttonInOnclickSel = clickSel("#innerbtn");
  results.buttonInOnclickAt = clickAt(btn);
})();

(function () {
  var word = el("span", { attrs: { role: "button", id: "word" }, text: "Go" });
  var link = el("a", { attrs: { href: "/here", id: "here" }, children: [word] });
  mount(word, [link]);
  results.roleButtonInLinkSel = clickSel("#word");
  results.roleButtonInLinkAt = clickAt(word);
})();

(function () {
  var link = el("a", { attrs: { href: "/item", id: "itemlink" }, text: "Item" });
  var item = el("li", { attrs: { role: "menuitem", id: "item" }, children: [link] });
  mount(link, [item]);
  results.menuLinkSel = clickSel("#itemlink");
  results.menuLinkAt = clickAt(link);
})();

// A light-DOM text input under a label for a non-file control still resolves
// as an entry; label forwarding does not swallow it.
(function () {
  var field = input({ attrs: { type: "text", id: "field" }, value: "" });
  var lab = label({ attrs: { for: "field" }, children: [field], control: field });
  mount(field, [lab]);
  results.textInputInLabel = clickSel("#field");
})();

// A native button inside a non-file label stays its own target.
(function () {
  var pay = el("button", { type: "submit", attrs: { id: "pay" }, text: "Pay" });
  var agree = input({ attrs: { type: "checkbox", id: "agree" } });
  var lab = label({ attrs: { for: "agree" }, children: [pay], control: agree });
  mount(pay, [lab, agree]);
  results.nativeButtonInLabel = clickSel("#pay");
})();

// A native link inside a non-file label stays its own target.
(function () {
  var link = el("a", { attrs: { href: "/next", id: "link" }, text: "Next" });
  var agree = input({ attrs: { type: "checkbox", id: "agree" } });
  var lab = label({ attrs: { for: "agree" }, children: [link], control: agree });
  mount(link, [lab, agree]);
  results.nativeLinkInLabel = clickSel("#link");
})();

// A role=button descendant is not native, so label forwarding applies; the
// action name is kept and the label's actionable control becomes the target.
(function () {
  var word = el("span", { attrs: { role: "button", id: "word" }, text: "Go" });
  var send = el("button", { type: "submit", attrs: { id: "send" }, text: "Submit" });
  var lab = label({ attrs: { for: "send" }, children: [word], control: send });
  mount(word, [lab, send]);
  results.labelActionName = clickSel("#word");
})();

// A file label's own actionable descendant is not swallowed by the chooser.
(function () {
  var pick = el("span", { attrs: { role: "button", id: "pick" }, text: "Pick" });
  var file = input({ attrs: { type: "file", id: "file" } });
  var lab = label({ attrs: { for: "file" }, children: [pick], control: file });
  mount(pick, [lab, file]);
  results.actionableFileChild = clickSel("#pick");
})();

// With no action of its own, a file label is the chooser.
(function () {
  var file = input({ attrs: { type: "file", id: "file" } });
  var lab = label({ attrs: { for: "file", id: "upload" }, text: "Upload", control: file });
  mount(lab, [lab, file]);
  results.fileLabel = clickSel("#upload");
})();

// A file label that is itself the clicked action (act === lab) stays a chooser.
(function () {
  var file = input({ attrs: { type: "file", id: "file" } });
  var lab = label({ attrs: { for: "file", id: "actionfilelabel", role: "button" }, text: "Choose", control: file });
  mount(lab, [lab, file]);
  results.fileLabelAction = clickSel("#actionfilelabel");
})();

process.stdout.write(JSON.stringify(results));
`

func runTargetProbe(t *testing.T) map[string]TargetInfo {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the real-browser job covers the probe")
	}
	script := "const __probe = " + targetProbeScript + ";\n" + probeFixtureJS
	path := filepath.Join(t.TempDir(), "probe.js")
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, path)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("node: %v %s", err, errb.String())
	}
	var res map[string]TargetInfo
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("probe results: %q %v", out.String(), err)
	}
	return res
}

func TestTargetProbeComposedAncestorsAndLabelForwarding(t *testing.T) {
	res := runTargetProbe(t)

	// A label forwards the click to its control, so content in a shadow root
	// under a label stays unresolved.
	if got := res["shadowUnderLabel"]; got.Resolved || !strings.Contains(got.Reason, "shadow root") {
		t.Fatalf("shadowUnderLabel: a click across a shadow boundary under a label must be unresolved: %+v", got)
	}
	// The composed walk reaches the outer button the click bubbles to, so the
	// click is judged as that button (an actionable commit, never a fill).
	for _, name := range []string{"shadowUnderButton", "slottedUnderShadowButton"} {
		got := res[name]
		if !got.Resolved || got.Tag != "button" || !got.Actionable {
			t.Fatalf("%s: a click across a shadow boundary must resolve as the actionable outer button: %+v", name, got)
		}
	}

	// A light-DOM child slotted into a host under a light-DOM button is still
	// that button's descendant: contains is true, so closest resolves it.
	lightSlot := res["slottedUnderLightButton"]
	if !lightSlot.Resolved || lightSlot.Tag != "button" {
		t.Fatalf("a slotted light-DOM click under a light-DOM button was not resolved as the button: %+v", lightSlot)
	}

	// Light-DOM ancestors that closest already reaches must not be mistaken for
	// shadow-boundary ancestors: each of these resolves as the element itself.
	for _, f := range []struct{ name, tag string }{
		{"buttonInOnclickSel", "button"}, {"buttonInOnclickAt", "button"},
		{"roleButtonInLinkSel", "span"}, {"roleButtonInLinkAt", "span"},
		{"menuLinkSel", "a"}, {"menuLinkAt", "a"},
	} {
		got := res[f.name]
		if !got.Resolved || got.Tag != f.tag {
			t.Fatalf("%s: a light-DOM click under a same-tree ancestor was not resolved as %q: %+v", f.name, f.tag, got)
		}
	}

	field := res["textInputInLabel"]
	if !field.Resolved || field.Tag != "input" || !field.Entry || field.FileChooser {
		t.Fatalf("a text input under a label for a non-file control was not an entry: %+v", field)
	}

	pay := res["nativeButtonInLabel"]
	if !pay.Resolved || pay.Tag != "button" || !pay.Actionable || pay.FileChooser || pay.Entry || pay.Name != "Pay" {
		t.Fatalf("native button inside a non-file label was reclassified: %+v", pay)
	}

	link := res["nativeLinkInLabel"]
	if !link.Resolved || link.Tag != "a" || !link.Actionable || link.FileChooser || !strings.HasSuffix(link.Href, "/next") {
		t.Fatalf("native link inside a non-file label was reclassified: %+v", link)
	}

	word := res["labelActionName"]
	if !word.Resolved || word.Tag != "button" || !word.Actionable || word.FileChooser {
		t.Fatalf("label forwarding did not resolve to its actionable control: %+v", word)
	}
	if word.Name != "Submit Go" {
		t.Fatalf("label forwarding dropped the action name: %q", word.Name)
	}

	pick := res["actionableFileChild"]
	if !pick.Resolved || pick.Tag != "span" || pick.FileChooser || !pick.Actionable {
		t.Fatalf("a file label's own action was swallowed by the chooser: %+v", pick)
	}

	upload := res["fileLabel"]
	if !upload.Resolved || upload.Tag != "label" || !upload.FileChooser || upload.InputType != "file" {
		t.Fatalf("a file label with no action was not a chooser: %+v", upload)
	}

	action := res["fileLabelAction"]
	if !action.Resolved || action.Tag != "label" || !action.FileChooser || action.InputType != "file" || !action.Actionable {
		t.Fatalf("a file label that is its own action was not a chooser: %+v", action)
	}
}
