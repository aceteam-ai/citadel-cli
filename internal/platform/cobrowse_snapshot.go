package platform

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/aceteam-ai/citadel-cli/internal/cobrowsesensitive"
)

// SnapshotV1 is the status capability value for Snapshot. A platform must not
// send the snapshot action to a node whose session status lacks it.
const SnapshotV1 = "snapshot_v1"

// Bounds on one snapshot. The page enforces them before anything crosses CDP
// and decodePageNodes enforces them again.
const (
	MaxSnapshotNodes = 300
	maxSnapshotChars = 32768
	maxPageNodeName  = 500
)

// ErrNotWebPage refuses a page read outside http and https, which includes the
// browser's own account pages.
var ErrNotWebPage = errors.New("the active page is not a web page")

// PageNode is one visible item of the page: a control, a heading, a container
// or a run of text (role "text"). It never carries a field's value.
type PageNode struct {
	Role string `json:"role"`
	Name string `json:"name,omitempty"`
	// NameFrom is "attribute" when Name comes from an attribute such as
	// aria-label, which a person looking at the page does not see.
	NameFrom string `json:"name_from,omitempty"`
	Level    int    `json:"level,omitempty"`
	// Depth counts the enclosing container nodes in the list.
	Depth int `json:"depth,omitempty"`
	// Selector is positional and valid for the top document as it was read.
	// It is absent for an element inside a shadow root.
	Selector string `json:"selector,omitempty"`
	// X and Y are the center in viewport pixels, set when it is in view and
	// either the node came from FindText or it has no selector.
	X *int `json:"x,omitempty"`
	Y *int `json:"y,omitempty"`

	Checked  *bool `json:"checked,omitempty"`
	Expanded *bool `json:"expanded,omitempty"`
	Disabled bool  `json:"disabled,omitempty"`
	// Filled says whether a text field has content; absent when Sensitive.
	Filled    *bool `json:"filled,omitempty"`
	Sensitive bool  `json:"sensitive,omitempty"`
}

// SnapshotResult is a bounded view of the page in reading order.
type SnapshotResult struct {
	Nodes []PageNode `json:"nodes"`
	// DroppedNodes counts text nodes withheld, in whole or part, as not visible.
	DroppedNodes int  `json:"dropped_nodes"`
	Truncated    bool `json:"truncated"`
}

// pageNodesScript walks the rendered tree once and returns the visible nodes.
// Field contents (input, textarea, select, editable hosts) are never walked or
// returned. Every returned string is visible text, a fixed role, a positional
// selector, or a name marked as coming from an attribute.
const pageNodesScript = `(function(opts){
  if (location.protocol !== "http:" && location.protocol !== "https:") return {error: "not_web_page"};
` + cobrowsesensitive.AutocompleteScript + perceivableTextScript + `
  var P = perceivable, EP = Element.prototype;
  var ROLES = /^(link|button|checkbox|radio|switch|tab|menuitem|menuitemcheckbox|menuitemradio|option|treeitem|combobox|slider|spinbutton|textbox|searchbox|heading|dialog|alertdialog|navigation|main|form|search)$/;
  var CONTAINER = /^(dialog|alertdialog|navigation|main|form|search)$/;
  var nodes = [], chars = 0, visited = 0, truncated = false, stop = false, deadline = Date.now() + 3000;
  function attr(e, n) { return EP.getAttribute.call(e, n) || ""; }
  function clean(s) { return String(s).replace(/\s+/g, " ").replace(/[\p{C}\u{FE00}-\u{FE0F}\u{E0100}-\u{E01EF}]/gu, "").trim(); }
  function clip(s, n) { return s.length > n ? s.slice(0, n-1) + "\u2026" : s; }
  function isField(e) {
    return /^(input|textarea|select)$/.test(e.localName) || e.isContentEditable === true ||
      /^(textbox|searchbox)$/i.test(attr(e, "role").trim());
  }
  function skipped(e) { return /^(script|style|noscript|template|head|title|datalist|iframe|frame|object|embed)$/.test(e.localName); }
  function children(e) {
    var s = P.shadowOf(e);
    if (s) return P.kids(s);
    if (e.localName === "slot" && e.assignedNodes) { var a = e.assignedNodes(); if (a.length) return a; }
    return P.kids(e);
  }
  // readable joins the visible text under e, leaving out every field.
  function readable(e, depth) {
    if (skipped(e) || isField(e) || depth > 200 || ++visited > 20000 || P.info(e).cs.display === "none") return "";
    var out = "";
    Array.prototype.forEach.call(children(e), function(c) {
      if (c.nodeType === 3) out += seen(c);
      else if (c.nodeType === 1) out += c.localName === "br" ? " " : P.info(c).cs.display === "inline" ? readable(c, depth+1) : " " + readable(c, depth+1) + " ";
    });
    return out;
  }
  // Each text node is judged once, so the dropped count is not inflated.
  var texts = new Map();
  function seen(t) { if (!texts.has(t)) texts.set(t, P.text(t)); return texts.get(t); }
  function inputType(e) { return e.localName === "input" ? String(e.type).toLowerCase() : ""; }
  function roleOf(e) {
    var given = attr(e, "role").trim().toLowerCase().split(/\s+/)[0], tag = e.localName;
    if (tag === "input") {
      var t = inputType(e);
      if (t === "hidden") return "";
      if (/^(submit|button|reset|image)$/.test(t)) return "button";
      if (t === "checkbox") return given === "switch" ? "switch" : "checkbox";
      return t === "radio" ? "radio" : t === "range" ? "slider" : t === "number" ? "spinbutton" : t === "search" ? "searchbox" : t === "file" ? "file" : "textbox";
    }
    if (tag === "textarea") return "textbox";
    if (tag === "select") return "combobox";
    if (tag === "iframe" || tag === "frame") return "iframe";
    if (ROLES.test(given)) return given;
    if (e.isContentEditable === true) return "textbox";
    if (tag === "a") return EP.hasAttribute.call(e, "href") ? "link" : "";
    if (tag === "button" || tag === "summary") return "button";
    if (/^h[1-6]$/.test(tag)) return "heading";
    return tag === "dialog" || tag === "main" || tag === "form" ? tag : tag === "nav" ? "navigation" : "";
  }
  function nameOf(e, role) {
    var field = isField(e), out = "", root = P.info(e) && EP.getRootNode.call(e);
    if (!field && !CONTAINER.test(role)) out = clean(readable(e, 0));
    if (!out && field && e.labels) out = clean(Array.prototype.map.call(e.labels, function(l){ return readable(l, 0); }).join(" "));
    if (!out) out = clean(attr(e, "aria-labelledby").split(/\s+/).slice(0, 8).map(function(id) {
      var l = id && (root.nodeType === 9 ? Document : DocumentFragment).prototype.getElementById.call(root, id);
      return l ? readable(l, 0) : "";
    }).join(" "));
    if (!out && /^(submit|button|reset)$/.test(inputType(e)) && P.label(e)) out = clean(e.value);
    if (out) return {name: out};
    var img = field || CONTAINER.test(role) ? null : EP.querySelector.call(e, "img[alt]:not([alt=''])");
    out = clean(attr(e, "aria-label")) || (img && P.box(img) ? clean(attr(img, "alt")) : "") ||
      (inputType(e) === "image" ? clean(attr(e, "alt")) : "") || clean(attr(e, "title")) || (field ? clean(attr(e, "placeholder")) : "");
    return out ? {name: out, name_from: "attribute"} : {name: ""};
  }
  // The getter comes from the prototype: a control named like it would shadow it.
  var before = Object.getOwnPropertyDescriptor(EP, "previousElementSibling").get;
  // selectorOf is positional on purpose: ids, classes and custom tag names are
  // page-chosen strings that a person looking at the page never sees.
  function selectorOf(e) {
    var steps = [];
    for (var x = e; x !== P.html; x = P.parentOf(x)) {
      var up = P.parentOf(x);
      if (!up || up.nodeType !== 1) return "";
      var i = 1;
      for (var s = before.call(x); s; s = before.call(s)) i++;
      steps.unshift(":nth-child(" + i + ")");
    }
    var out = [":root"].concat(steps).join(">");
    return out.length <= 1024 ? out : "";
  }
  function place(n, e, always) {
    n.selector = selectorOf(e);
    var r = P.rectOf(e), x = Math.round(r.left + r.width/2), y = Math.round(r.top + r.height/2);
    if ((always || !n.selector) && x >= 0 && y >= 0 && x < innerWidth && y < innerHeight) { n.x = x; n.y = y; }
  }
  function matchAt(s) {
    s = s.toLowerCase();
    var q = clean(opts.find).toLowerCase();
    return opts.exact ? (s === q ? 0 : -1) : s.indexOf(q);
  }
  function add(n, e) {
    if (stop) return;
    var max = n.role === "text" ? 500 : 160;
    if (opts.find) {
      var at = matchAt(n.name);
      if (at < 0) return;
      // Keep the match itself inside a name that has to be cut.
      if (at + opts.find.length > max) n.name = "\u2026" + n.name.slice(Math.max(0, at - 40));
    }
    n.name = clip(n.name, max);
    if (opts.find || n.role !== "text") place(n, e, !!opts.find);
    var cost = n.name.length + (n.selector || "").length;
    if (nodes.length >= opts.nodes || chars + cost > opts.chars) { truncated = stop = true; return; }
    chars += cost;
    nodes.push(n);
  }
  function state(n, e) {
    var tri = function(v){ return v === "true" ? true : v === "false" ? false : undefined; };
    if (/^(checkbox|radio)$/.test(inputType(e))) n.checked = e.checked === true;
    else if (/^(checkbox|radio|switch|menuitemcheckbox|menuitemradio)$/.test(n.role)) n.checked = tri(attr(e, "aria-checked"));
    n.expanded = tri(attr(e, "aria-expanded"));
    n.disabled = e.disabled === true || attr(e, "aria-disabled") === "true";
    if (!isField(e) || !/^(textbox|searchbox|spinbutton)$/.test(n.role)) return;
    if (sensitiveField(attr(e, "type"), attr(e, "autocomplete"), attr(e, "name"), attr(e, "id")) || inputType(e) === "password") n.sensitive = true;
    else if (/^(input|textarea)$/.test(e.localName)) n.filled = e.value !== "";
  }
  // run is the text collected since the last block or control boundary.
  var run = {el: null, text: "", parts: []};
  function flush(depth) {
    var t = clean(run.text), e = run.el;
    // A match inside one inline element points at that element, not its block.
    if (t && opts.find) run.parts.some(function(p){ if (matchAt(clean(p.text)) < 0) return false; e = p.el; return true; });
    if (t) add({role: "text", name: t, depth: depth}, e);
    run.text = ""; run.parts = [];
  }
  function walk(e, depth, level, quiet) {
    if (stop) return;
    if (level > 200 || ++visited > 20000 || Date.now() > deadline) { truncated = true; stop = level <= 200; return; }
    var role = roleOf(e), cs = P.info(e).cs;
    if (cs.display === "none" || (skipped(e) && role !== "iframe")) return;
    var field = isField(e), block = cs.display !== "inline" && cs.display !== "contents", outer = run.el;
    if (role || block) { flush(depth); run.el = e; }
    var inner = depth, hush = quiet;
    if (role) {
      var named = nameOf(e, role), container = CONTAINER.test(role);
      // A control with no box of its own still counts when its text shows.
      if ((P.box(e) || (named.name && !named.name_from && !field)) && !(role === "form" && !named.name)) {
        var n = {role: role, name: named.name, name_from: named.name_from, depth: depth};
        if (role === "heading") n.level = Number(attr(e, "aria-level")) || Number((/^h([1-6])$/.exec(e.localName) || [])[1]) || 2;
        if (!container && role !== "heading" && role !== "iframe") state(n, e);
        add(n, e);
        if (container) inner++;
      }
      if (!container) hush = true;
    }
    if (!field && role !== "iframe") Array.prototype.forEach.call(children(e), function(c) {
      if (c.nodeType === 1) { if (c.localName === "br") run.text += " "; walk(c, inner, level+1, hush); }
      else if (c.nodeType === 3 && !stop) { var t = seen(c); if (!hush) { run.text += t; if (P.parentOf(c).nodeType === 1) run.parts.push({el: P.parentOf(c), text: t}); } }
    });
    if (role || block) { flush(inner); run.el = outer; }
  }
  walk(P.html, 0, 0, false);
  return {nodes: nodes, dropped_nodes: P.dropped, truncated: truncated || visited > 20000};
})`

// Snapshot reads the visible controls, headings and text of the active page's
// top document. It is a read: nothing is focused, scrolled or dispatched, and
// it is refused while a human drives.
func (m *CobrowseSessionManager) Snapshot(id string) (SnapshotResult, error) {
	value, err := m.readPageNodes(id, map[string]any{"nodes": MaxSnapshotNodes, "chars": maxSnapshotChars})
	if err != nil {
		return SnapshotResult{}, err
	}
	return decodePageNodes(value, MaxSnapshotNodes)
}

func (m *CobrowseSessionManager) readPageNodes(id string, opts map[string]any) (any, error) {
	encoded, err := json.Marshal(opts)
	if err != nil {
		return nil, err
	}
	return m.readMainFrame(id, "citadel-snapshot", pageNodesScript+"("+string(encoded)+")")
}

func decodePageNodes(value any, maxNodes int) (SnapshotResult, error) {
	if obj, _ := value.(map[string]any); obj["error"] == "not_web_page" {
		return SnapshotResult{}, ErrNotWebPage
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return SnapshotResult{}, err
	}
	var result SnapshotResult
	if err := json.Unmarshal(encoded, &result); err != nil || result.Nodes == nil {
		return SnapshotResult{}, fmt.Errorf("the page could not be read")
	}
	if len(result.Nodes) > maxNodes {
		result.Nodes, result.Truncated = result.Nodes[:maxNodes], true
	}
	for i := range result.Nodes {
		n := &result.Nodes[i]
		n.Name = cleanNodeName(n.Name)
		if len(n.Selector) > MaxCobrowseSelectorLen {
			n.Selector = ""
		}
	}
	return result, nil
}

// cleanNodeText removes characters that render as nothing, so text cannot be
// smuggled past the person watching.
func cleanNodeText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.C, r) || unicode.Is(unicode.Variation_Selector, r) {
			return -1
		}
		return r
	}, s)
}

// cleanNodeName is cleanNodeText with the length cap.
func cleanNodeName(s string) string {
	s = cleanNodeText(s)
	if runes := []rune(s); len(runes) > maxPageNodeName {
		s = string(runes[:maxPageNodeName])
	}
	return s
}
