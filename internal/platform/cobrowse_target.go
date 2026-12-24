package platform

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"

	"github.com/aceteam-ai/citadel-cli/internal/cobrowsesensitive"
)

// TargetProbe names the action whose target InspectTarget describes.
type TargetProbe struct {
	// Kind is "click", "key", "select" or "type". Key and type describe the
	// focused element; click and select describe the selector or point.
	Kind     string
	Selector string
	X, Y     *float64
	// Frame names the iframe the target is in, as the actions do; empty is the
	// top document. It cannot be combined with a point.
	Frame string `json:"-"`
}

// TargetRect is the target's box in CSS pixels, with the viewport size.
type TargetRect struct {
	X  float64 `json:"x"`
	Y  float64 `json:"y"`
	W  float64 `json:"w"`
	H  float64 `json:"h"`
	VW float64 `json:"vw"`
	VH float64 `json:"vh"`
}

// FormFile is submission metadata only. Bytes and local paths never leave the
// browser. Empty, unselected file controls are bound but not shown as files.
type FormFile struct {
	Field        string `json:"field"`
	Name         string `json:"name"`
	Size         int64  `json:"size"`
	Type         string `json:"type"`
	LastModified int64  `json:"last_modified,omitempty"`
}

// TargetInfo describes what an action is about to act on. It is read inside
// the page and decoded without interpretation; the local-mode commit
// classifier (localcobrowse.Classify) decides what it means. ContentHash binds
// the text of the form or composer the action would send, so the action
// fingerprint changes if any of it does; the text itself stays in the page and
// password, one-time-code and payment-card fields are excluded.
type TargetInfo struct {
	// Resolved is false when the target could not be identified (nothing at
	// the point, a canvas, a nested frame). Callers must treat that as a
	// commit: an unknown target is never assumed harmless.
	Resolved bool   `json:"resolved"`
	Reason   string `json:"reason,omitempty"`
	PageURL  string `json:"page_url,omitempty"`
	// TopURL is set for a target in an iframe: PageURL is then the frame's own
	// document and TopURL the page that embeds it.
	TopURL    string `json:"top_url,omitempty"`
	Tag       string `json:"tag,omitempty"`
	Role      string `json:"role,omitempty"`
	InputType string `json:"input_type,omitempty"`
	// FileChooser is derived only from a native file input or a label's native
	// associated file control, never from attributes on the label itself.
	FileChooser bool   `json:"file_chooser,omitempty"`
	Name        string `json:"name,omitempty"`
	Href        string `json:"href,omitempty"`
	Actionable  bool   `json:"actionable,omitempty"`
	Entry       bool   `json:"entry,omitempty"`
	// Editable is set for a type target: the element is an input, textarea or
	// contenteditable host the edit contract would accept.
	Editable bool `json:"editable,omitempty"`
	// Hidden is set for a type selector whose target cannot be seen: an empty
	// box, wholly outside the viewport, visibility hidden, or opacity below 0.1.
	Hidden bool `json:"hidden,omitempty"`
	// Sensitive is set for a password or one-time-code field reached through a
	// type selector, which local mode never types into.
	Sensitive  bool   `json:"sensitive,omitempty"`
	Composer   bool   `json:"composer,omitempty"`
	Search     bool   `json:"search,omitempty"`
	AutoSubmit bool   `json:"auto_submit,omitempty"`
	InForm     bool   `json:"in_form,omitempty"`
	FormMethod string `json:"form_method,omitempty"`
	FormAction string `json:"form_action,omitempty"`
	// FormEnctype and FormTarget are the effective submission encoding and
	// target, after any submitter override (formenctype, formtarget).
	FormEnctype string `json:"form_enctype,omitempty"`
	FormTarget  string `json:"form_target,omitempty"`
	// FormOverrides is the presence and raw value of every submission-affecting
	// attribute on the form and its submitter (present-but-empty differs from
	// absent). It is only hashed.
	FormOverrides string     `json:"form_overrides,omitempty"`
	FormHasSubmit bool       `json:"form_has_submit,omitempty"`
	Rect          TargetRect `json:"rect"`
	// ContentHash is the SHA-256 (hex) of the complete form and composer
	// content, computed in the page; the content itself never leaves it.
	ContentHash string `json:"content_hash,omitempty"`
	// Oversized is set when the content is too large to hash in full. Such a
	// target is a commit whose approval can never be redeemed.
	Oversized bool       `json:"oversized,omitempty"`
	FormFiles []FormFile `json:"form_files,omitempty"`
	// GuardToken binds a resolved DOM element and its classification to one
	// document. It is checked again before a guarded click dispatches input.
	GuardToken string `json:"guard_token,omitempty"`
	// Link attributes used by the node-side safe navigation classifier. They
	// are bound into GuardToken but do not need to leave the node.
	LinkTarget   string  `json:"-"`
	LinkRel      string  `json:"-"`
	LinkDownload bool    `json:"-"`
	LinkPing     bool    `json:"-"`
	LinkScript   bool    `json:"-"`
	ShadowUnsafe bool    `json:"-"`
	PlainLink    bool    `json:"-"`
	GuardX       float64 `json:"-"`
	GuardY       float64 `json:"-"`
	GuardPoint   bool    `json:"-"`
	OuterAction  bool    `json:"-"`
	Disclosure   bool    `json:"-"`
	NativeEntry  bool    `json:"-"`
	NativeToggle bool    `json:"-"`
}

// FormDigestScript is the in-page encoding and hash of a form's fields, shared
// with the tests that run it under Node. formDigest takes an ordered array of
// [name, id, type, value, checked] tuples and hashes its JSON encoding, which
// is unambiguous: no delimiter inside a name or value can move a field boundary
// (a textarea msg="hello\nrecipient=bob" differs from msg="hello" followed by a
// hidden recipient="bob").
const FormDigestScript = `
	// SHA-256 over the UTF-8 bytes of a string, synchronous (SubtleCrypto is
	// async and only on secure contexts). Constants are derived from primes.
	function sha256hex(str){
		var K = [], H = [], n = 2, i, j;
		function frac(x){ return ((x - Math.floor(x)) * 4294967296) | 0; }
		for (var c = 0; c < 64; n++) {
			var prime = true; for (j = 2; j * j <= n; j++) if (n % j === 0) { prime = false; break; }
			if (!prime) continue;
			if (c < 8) H[c] = frac(Math.pow(n, 1 / 2));
			K[c++] = frac(Math.pow(n, 1 / 3));
		}
		var data = new TextEncoder().encode(str), l = data.length;
		var total = (((l + 9) + 63) >> 6) << 6, buf = new Uint8Array(total);
		buf.set(data); buf[l] = 0x80;
		var dv = new DataView(buf.buffer);
		dv.setUint32(total - 8, Math.floor(l / 536870912)); dv.setUint32(total - 4, (l << 3) >>> 0);
		var w = new Array(64);
		function rr(x, k){ return (x >>> k) | (x << (32 - k)); }
		for (var off = 0; off < total; off += 64) {
			for (i = 0; i < 16; i++) w[i] = dv.getUint32(off + i * 4);
			for (i = 16; i < 64; i++) {
				var s0 = rr(w[i-15], 7) ^ rr(w[i-15], 18) ^ (w[i-15] >>> 3);
				var s1 = rr(w[i-2], 17) ^ rr(w[i-2], 19) ^ (w[i-2] >>> 10);
				w[i] = (w[i-16] + s0 + w[i-7] + s1) | 0;
			}
			var a = H[0], b = H[1], cc = H[2], d = H[3], e = H[4], f = H[5], g = H[6], h = H[7];
			for (i = 0; i < 64; i++) {
				var S1 = rr(e, 6) ^ rr(e, 11) ^ rr(e, 25), ch = (e & f) ^ (~e & g);
				var t1 = (h + S1 + ch + K[i] + w[i]) | 0;
				var S0 = rr(a, 2) ^ rr(a, 13) ^ rr(a, 22), mj = (a & b) ^ (a & cc) ^ (b & cc);
				var t2 = (S0 + mj) | 0;
				h = g; g = f; f = e; e = (d + t1) | 0; d = cc; cc = b; b = a; a = (t1 + t2) | 0;
			}
			H[0] = (H[0] + a) | 0; H[1] = (H[1] + b) | 0; H[2] = (H[2] + cc) | 0; H[3] = (H[3] + d) | 0;
			H[4] = (H[4] + e) | 0; H[5] = (H[5] + f) | 0; H[6] = (H[6] + g) | 0; H[7] = (H[7] + h) | 0;
		}
		return H.map(function(x){ return ("00000000" + (x >>> 0).toString(16)).slice(-8); }).join("");
	}
	function formDigest(tuples){ return sha256hex(JSON.stringify(tuples)); }
`

// FormSnapshotScript builds the ordered snapshot of everything a browser would
// submit for an action, shared with the tests that run it under Node against a
// fake env. The submitted entries come from the browser's own submission set,
// new FormData(form, submitter): that covers select-multiple, disabled controls,
// controls joined by form=, form-associated custom elements (whatever they pass
// to setFormValue) and the submitter's name and value by definition. Entries are
// encoded as [name, kind, value] tuples in order; files use
// [name, "file", fileName, size, type, lastModified]. Unreadable metadata or a
// FormData constructor that throws makes the target unverifiable (bad).
// Password and password/one-time-code autocomplete entries are dropped by
// control name. Other masked fields remain bound in the in-page digest without
// returning their values. Composers outside the form (the focused one,
// or the target) are added from their own text; one whose value cannot be read
// is bad too. env supplies the DOM reads at prototype level, so a control named
// "elements" or "getAttribute" cannot shadow them.
const FormSnapshotScript = cobrowsesensitive.AutocompleteScript + `
	function buildSnapshot(env, form, sub, t, focus, tIsEntry){
		var tuples = [], files = [], bad = "";
		function fileTuple(name, val){
			var f;
			try { f = env.fileMeta(val); } catch (x) { bad = "the file metadata could not be read"; return; }
			if (!f || typeof f.name !== "string" || typeof f.type !== "string" || !Number.isSafeInteger(f.size) || f.size < 0 || !Number.isSafeInteger(f.lastModified)) {
				bad = "the file metadata could not be read"; return;
			}
			// FormData synthesizes a fresh empty File for an unselected input.
			// Its timestamp changes on each read; it is not an attached file.
			var empty = f.name === "" && f.size === 0, modified = empty ? 0 : f.lastModified;
			tuples.push([name, "file", f.name, f.size, f.type, modified]);
			if (!empty) files.push({field:name, name:f.name, size:f.size, type:f.type, last_modified:modified});
			if (files.length > 128) bad = "the form has too many attached files to display";
		}
		if (form) {
			var fd = null;
			try { fd = env.formData(form, sub); } catch (x) { bad = "the browser could not build this form's submission"; }
			if (!bad) {
				// Password and one-time-code controls are never bound, and their
				// entries are dropped by name. That is only safe when EVERY control
				// with that name is itself sensitive: if any other control
				// associated with the form (form.elements, and the submitter)
				// shares the name, whatever its checked, disabled or type state,
				// the target is unverifiable. Counting entries is not sound (an
				// unchecked sensitive checkbox submits nothing while a hidden
				// field of the same name does).
				var sens = {}, other = {}, exp = {};
				var els = env.elements(form);
				if (sub && els.indexOf(sub) < 0) els = els.concat([sub]);
				for (var i = 0; i < els.length; i++) {
					var nm0 = String(els[i].name || "");
					if (!nm0) continue; // an unnamed control submits nothing
					var ty = String(els[i].type || "").toLowerCase(), ac = String(env.attr(els[i], "autocomplete") || "");
					var key0 = "n:" + nm0;
					if (fingerprintExcludedField(ty, ac)) {
						sens[key0] = true;
						exp[key0] = exp[key0] || [];
						// What this control contributes if the submission is the browser's:
						// only an enabled control, a checked checkable one, or the submitter.
						var okc = !env.disabled(els[i]);
						if (/^(checkbox|radio)$/.test(ty)) okc = okc && !!els[i].checked;
						if (/^(submit|image|button|reset)$/.test(ty)) okc = okc && els[i] === sub;
						if (okc && typeof els[i].value === "string") exp[key0].push(els[i].value.replace(/\r\n?/g, "\n"));
					}
					else other[key0] = true;
				}
				var skip = sens;
				for (var key in sens) { if (other[key]) { bad = "a password or one-time-code field shares its name with another control"; } }
				var entries = env.entries(fd), got = {};
				// What the browser submitted under a sensitive name must be exactly
				// what the successful sensitive controls contribute, count and
				// value (compared in the page; values are never sent out). Anything
				// extra, such as an entry a formdata handler added beside a disabled
				// password or an unchecked one-time-code checkbox, is unverifiable.
				for (var e2 = 0; e2 < entries.length; e2++) {
					var k2 = "n:" + String(entries[e2][0]);
					if (sens[k2] && env.isFile(entries[e2][1])) { bad = "a file entry shares its name with a password or one-time-code field"; break; }
					if (sens[k2]) { got[k2] = got[k2] || []; got[k2].push(env.isFile(entries[e2][1]) ? "\u0000file" : String(entries[e2][1]).replace(/\r\n?/g, "\n")); }
				}
				for (var key2 in sens) {
					var g = (got[key2] || []).slice().sort(), x = exp[key2].slice().sort();
					if (g.length !== x.length) { bad = "an entry shares its name with a password or one-time-code field"; break; }
					for (var z = 0; z < g.length; z++) { if (g[z] !== x[z]) { bad = "an entry under a password or one-time-code field's name does not match it"; break; } }
				}
				if (!bad) {
					for (var m2 = 0; m2 < entries.length; m2++) {
						var name = String(entries[m2][0]), val = entries[m2][1];
						if (skip["n:" + name]) continue;
						if (env.isFile(val)) fileTuple(name, val);
						else tuples.push([name, "string", String(val)]);
						if (bad) break;
					}
				}
			}
		}
		function add(c, mustRead){
			var tag = String(c.tagName || "").toLowerCase();
			if (env.disabled(c)) return;
			var ty = String(c.type || "").toLowerCase();
			if (ty === "file") {
				try {
					var picked = env.files(c);
					for (var fi = 0; fi < picked.length; fi++) fileTuple(String(c.name || ""), picked[fi]);
				} catch (x) { bad = "the file metadata could not be read"; }
				return;
			}
			if (/^(password|submit|button|reset|image)$/.test(ty)) return;
			var ac = String(env.attr(c, "autocomplete") || "");
			if (fingerprintExcludedField(ty, ac)) return;
			var v;
			if (tag === "select") v = Array.prototype.map.call(c.selectedOptions || [], function(o){ return o.value; }).join("\u0000");
			else if (c.isContentEditable) v = env.text(c);
			else if (typeof c.value === "string") v = c.value;
			else { if (mustRead) bad = "a text control's value cannot be read"; return; }
			tuples.push(["(page)", ty || tag, v]);
		}
		if (!bad) {
			if (focus && focus !== t && (focus.tagName === "TEXTAREA" || focus.isContentEditable || focus.tagName === "INPUT") && !(form && env.inForm(form, focus))) add(focus, false);
			if (t && !(form && env.inForm(form, t)) && (tIsEntry || String(t.tagName || "").toLowerCase() === "select" || String(t.type || "").toLowerCase() === "file")) add(t, true);
		}
		return {tuples: tuples, files: files, bad: bad};
	}
	// normTarget keeps a browsing-context name exactly (names are case-sensitive)
	// and lower-cases only the reserved keywords.
	function normTarget(s){ s = String(s || ""); return /^_(self|blank|parent|top)$/i.test(s) ? s.toLowerCase() : s; }
	// inspectForm returns what an action would submit: the digest of the
	// submission snapshot and the effective submission (action, method, enctype,
	// target) after any override by the submitter, which is the clicked submit
	// button or, for Enter in a field, the form's default (first enabled submit)
	// button. The submitter's own name, id, type and value are folded into the
	// digest. bad or oversized means the target cannot be verified in full.
	function inspectForm(env, form, t, focus, tIsEntry, maxc){
		var r = {bad: "", oversized: false, digest: "", files: [], action: "", method: "", enctype: "", target: "", overrides: ""};
		var sub = null;
		if (form) {
			var els = env.elements(form);
			var isSub = function(c){ var y = String(c.type || "").toLowerCase(); return (String(c.tagName).toUpperCase() === "BUTTON" || String(c.tagName).toUpperCase() === "INPUT") && (y === "submit" || y === "image"); };
			if (t && isSub(t)) sub = t;
			if (!sub) { for (var q = 0; q < els.length; q++) { if (isSub(els[q]) && !env.disabled(els[q])) { sub = els[q]; break; } } }
			// Present-but-empty is not absent: an empty formaction resolves to the
			// document URL and an empty formtarget is still an override, so each
			// attribute's presence and raw value are bound alongside the effective
			// result. formnovalidate, novalidate and accept-charset change how the
			// submission behaves and are bound too.
			var pick = function(subAttr, formAttr){
				if (sub && env.has(sub, subAttr)) return String(env.attr(sub, subAttr) || "");
				return String(env.attr(form, formAttr) || "");
			};
			var pr = function(e, n){
				if (!e || !env.has(e, n)) return [n, 0, ""];
				var raw = String(env.attr(e, n) || "");
				if (/target$/.test(n)) raw = normTarget(raw);
				else if (/(method|enctype)$/.test(n)) raw = raw.toLowerCase();
				return [n, 1, raw];
			};
			var fa = sub && env.has(sub, "formaction") ? String(env.attr(sub, "formaction") || "") : String(env.attr(form, "action") || "");
			r.action = env.abs(fa || env.base());
			var m = pick("formmethod", "method").toLowerCase();
			r.method = (m === "post" || m === "dialog") ? m : "get";
			var en = pick("formenctype", "enctype").toLowerCase();
			r.enctype = (en === "multipart/form-data" || en === "text/plain") ? en : "application/x-www-form-urlencoded";
			r.target = normTarget(pick("formtarget", "target"));
			r.overrides = JSON.stringify([pr(sub, "formaction"), pr(sub, "formmethod"), pr(sub, "formenctype"), pr(sub, "formtarget"), pr(sub, "formnovalidate"),
				pr(form, "action"), pr(form, "method"), pr(form, "enctype"), pr(form, "target"), pr(form, "novalidate"), pr(form, "accept-charset")]);
		}
		var snap = buildSnapshot(env, form, sub, t, focus, tIsEntry);
		if (snap.bad) { r.bad = snap.bad; return r; }
		if (JSON.stringify(snap.tuples).length > maxc) { r.oversized = true; return r; }
		var d = formDigest(snap.tuples);
		if (sub) d = formDigest([d, [sub.name || "", sub.id || "", String(sub.type || "").toLowerCase(), sub.value === undefined ? "" : String(sub.value)]]);
		r.digest = d;
		r.files = snap.files;
		return r;
	}
`

const targetProbeScript = `(function(kind, selector, px, py, hostsID){
	var MAXC = 4000000, MAX_HOSTS = 256;
` + FormDigestScript + FormSnapshotScript + `
	function deepActive(){ var a = document.activeElement; while (a && a.shadowRoot && a.shadowRoot.activeElement) a = a.shadowRoot.activeElement; return a; }
	function deepPoint(x, y){ var e = document.elementFromPoint(x, y); while (e && e.shadowRoot) { var i = e.shadowRoot.elementFromPoint(x, y); if (!i || i === e) break; e = i; } return e; }
	// The parent a click bubbles to, crossing a visible slot or shadow root.
	function upComposed(n){
		if (n.assignedSlot) return n.assignedSlot;
		if (n.parentElement) return n.parentElement;
		var r = n.getRootNode ? n.getRootNode() : null;
		return (r && r.host) ? r.host : null;
	}
	// Node.contains stops at a shadow root; a click on a host's centre can land
	// on an element in its shadow tree, which is still that host's target.
	function composedContains(a, b){ for (var n = b; n; n = upComposed(n)) { if (n === a) return true; } return false; }
	// closest over the same composed path, so a control, label or form that
	// is a shadow host (or an ancestor of one) is found from inside its tree.
	function composedClosest(e, sel){ for (var n = e; n; n = upComposed(n)) { if (n.nodeType === 1 && n.matches && n.matches(sel)) return n; } return null; }
	// A match above from in a different tree (across a shadow boundary). Such
	// an outer control also receives the click, so the target is not judged by
	// the inner one alone.
	function crossTreeMatch(from, sel){
		var r = from.getRootNode ? from.getRootNode() : null;
		for (var n = upComposed(from); n; n = upComposed(n)) {
			if (n.nodeType === 1 && n.matches && n.matches(sel) && (n.getRootNode ? n.getRootNode() : null) !== r) return n;
		}
		return null;
	}
	// Elements on the click's path that could host a closed shadow root. Page
	// script cannot see a closed root (or the slot it assigns a light child to),
	// so the caller asks the browser about each of these over CDP.
	var SHADOW_HOST = /^(article|aside|blockquote|body|div|footer|h[1-6]|header|main|nav|p|section|span)$/;
	function closedHostCandidates(e){
		var c = [];
		for (var n = e; n; n = upComposed(n)) {
			var tg = String(n.localName || "").toLowerCase();
			if (n.nodeType === 1 && !n.shadowRoot && (tg.indexOf("-") > 0 || SHADOW_HOST.test(tg))) c.push(n);
		}
		return c;
	}
	function txt(e){ return (e.innerText || e.textContent || "").replace(/\s+/g, " ").trim(); }
	// The composed parent crosses a shadow boundary through a slot or a shadow
	// host; plain parentElement and closest stop at the root.
	function composedParent(n){
		if (!n) return null;
		if (n.assignedSlot) return n.assignedSlot;
		if (n.parentElement) return n.parentElement;
		var r = n.getRootNode ? n.getRootNode() : null;
		return (r && r.host) ? r.host : null;
	}
	// A click and label forwarding cross a shadow boundary, but closest does
	// not. Only flag an ancestor the plain tree cannot reach: Node.contains
	// does not cross shadow roots, so same-tree ancestors are skipped and only
	// host and slot-side ancestors are returned. Pointing content inside a
	// declarative shadow root can activate that outer control, so it is never
	// safe to describe as a fill.
	function composedBoundaryMatch(e, sel){
		if (!e || !e.matches || !e.contains) return null;
		for (var n = composedParent(e); n; n = composedParent(n)) {
			if (n.nodeType === 1 && n.matches(sel) && !n.contains(e)) return n;
		}
		return null;
	}
	function labelled(e){
		var ids = e.getAttribute("aria-labelledby");
		if (!ids) return "";
		return ids.split(/\s+/).map(function(i){ var n = document.getElementById(i); return n ? txt(n) : ""; }).join(" ").trim();
	}
	var ENTRY_SEL = "textarea,input,[contenteditable],[role=textbox],[role=searchbox],[role=combobox]";
	function isEntryEl(e){
		var t = (e.type || "").toLowerCase();
		var role = (e.getAttribute("role") || "").toLowerCase();
		return e.tagName === "TEXTAREA" || !!e.isContentEditable || role === "textbox" || role === "searchbox" || role === "combobox" ||
			(e.tagName === "INPUT" && !/^(checkbox|radio|button|submit|reset|image|file|hidden|range|color)$/.test(t));
	}
	// editField mirrors platform editTarget for a type selector: a field that
	// accepts text, is enabled, and is its own contenteditable host.
	function editField(e){
		if (!e || e.nodeType !== 1) return false;
		if (e.tagName === "TEXTAREA") return !(e.disabled || e.readOnly);
		if (e.tagName === "INPUT") {
			var ty = String(e.type || "text").toLowerCase();
			return ["text","search","url","tel","email","password","number"].indexOf(ty) >= 0 && !(e.disabled || e.readOnly);
		}
		if (e.isContentEditable) {
			if (document.designMode === "on") return false;
			if (e.parentElement && e.parentElement.isContentEditable) return false;
			return true;
		}
		return false;
	}
	// hiddenTarget is the Q4 visibility check. A page can shadow element
	// methods, so the box is read through the prototype.
	function hiddenTarget(e, cs){
		if (!cs) return true;
		if (cs.visibility === "hidden" || cs.visibility === "collapse") return true;
		var op = parseFloat(cs.opacity);
		if (!isNaN(op) && op < 0.1) return true;
		var r = Element.prototype.getBoundingClientRect.call(e);
		if (r.width <= 0 || r.height <= 0) return true;
		return r.bottom <= 0 || r.right <= 0 || r.top >= window.innerHeight || r.left >= window.innerWidth;
	}
	function attrOf(e, n){ try { return Element.prototype.getAttribute.call(e, n); } catch (x) { return ""; } }
	// A control's label comes from its own attributes. For a text-entry element,
	// or anything that holds one, the visible text and value are what someone
	// typed, so they are never used (they would leak into cards and the audit).
	function nameOf(e){
		var n = e.getAttribute("aria-label") || labelled(e) || e.title || "";
		if (isEntryEl(e)) return String(n || e.placeholder || "").replace(/\s+/g, " ").trim().slice(0, 200);
		var holdsEntry = !!(e.querySelector && e.querySelector(ENTRY_SEL));
		var t = (e.type || "").toLowerCase();
		if (!n && e.tagName === "INPUT" && (t === "submit" || t === "button" || t === "reset" || t === "image")) n = e.value || e.alt || "";
		if (!n && !holdsEntry && e.tagName !== "SELECT") n = txt(e);
		if (!n && e.labels && e.labels.length && !holdsEntry) n = txt(e.labels[0]);
		if (!n) n = e.alt || "";
		if (!n && !holdsEntry) { var img = e.querySelector && e.querySelector("img[alt],svg title"); if (img) n = img.alt || txt(img); }
		return String(n).replace(/\s+/g, " ").trim().slice(0, 200);
	}
	function abs(u){ try { return new URL(u, document.baseURI).href; } catch (e) { return ""; } }
	function shadowInPath(e){
		for (var n = e; n; n = n.assignedSlot || n.parentNode || n.host) {
			if (n instanceof ShadowRoot || n.shadowRoot) return true;
		}
		return false;
	}
	function identity(e){
		var ids = globalThis.__citadelTargetIds;
		if (!ids) ids = globalThis.__citadelTargetIds = {next: 1, elements: new WeakMap()};
		var id = ids.elements.get(e);
		if (!id) { id = ids.next++; ids.elements.set(e, id); }
		return id;
	}
	var out = {resolved: false, page_url: location.href};
	var el = null, clickX = null, clickY = null;
	if (kind === "key" || (kind === "type" && !selector)) {
		el = deepActive();
		if (!el || el === document.body || el === document.documentElement) {
			out.resolved = true; out.tag = "body"; out.target_identity = identity(document.body); return out;
		}
	} else if (selector) {
		el = document.querySelector(selector);
		if (!el) { out.reason = "no element matches"; return out; }
		if (kind === "click") {
			// Mirror what the real click does: scroll to the element, then click its
			// centre, which lands on whatever is there (a container's Send button).
			try { el.scrollIntoView({block: "center", inline: "center", behavior: "instant"}); } catch (e) {}
			var br = el.getBoundingClientRect();
			var cx = br.x + br.width / 2, cy = br.y + br.height / 2;
			if (!(br.width > 0 && br.height > 0 && cx >= 0 && cx < window.innerWidth && cy >= 0 && cy < window.innerHeight)) {
				out.reason = "click point is outside the viewport"; return out;
			}
			var hit = deepPoint(cx, cy);
			if (!hit || !composedContains(el, hit)) {
				out.reason = "another element covers the click point"; return out;
			}
			el = hit;
			clickX = cx; clickY = cy;
		}
	} else if (typeof px === "number" && typeof py === "number") {
		el = deepPoint(px, py);
		if (!el) { out.reason = "nothing at that point"; return out; }
		if (kind === "click") { clickX = px; clickY = py; }
	} else { out.reason = "no target"; return out; }
	var tag = el.tagName ? el.tagName.toLowerCase() : "";
	if (/^(iframe|frame|object|embed|canvas)$/.test(tag)) { out.reason = "target is inside " + tag; return out; }
	// A custom element with no open shadow root and nothing inside it is most
	// likely the host of a closed shadow root, whose contents cannot be read.
	if (tag.indexOf("-") > 0 && !el.shadowRoot && el.childElementCount === 0 && !txt(el)) { out.reason = "target is inside a closed shadow root"; return out; }
	var actSel = "button,a[href],input[type=submit],input[type=image],input[type=button],input[type=reset],[role=button],[role=link],[role=menuitem],[role=tab],summary,[onclick]";
	if (kind !== "click" && (composedBoundaryMatch(el, actSel) || composedBoundaryMatch(el, "label"))) {
		out.reason = "the target is inside a shadow root under an actionable ancestor";
		return out;
	}
	var act = kind === "click" ? composedClosest(el, actSel) : (el.matches && el.matches(actSel) ? el : null);
	if (kind === "click" && crossTreeMatch(act || el, actSel + ",label")) {
		out.reason = "the target is inside a shadow root under an actionable ancestor";
		return out;
	}
	var t = act || el;
	// Remote safe assertions are limited to an undecorated light-DOM link.
	// Local inspection still resolves shadow controls such as file inputs.
	out.shadow_unsafe = shadowInPath(el) || shadowInPath(t);
	out.plain_link = kind === "click" && t === el && t.tagName === "A" && !t.firstElementChild && !out.shadow_unsafe;
	if (clickX !== null) { out.hit_x = clickX; out.hit_y = clickY; }
	function fileInput(e) {
		try { return e instanceof HTMLInputElement && Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "type").get.call(e) === "file"; }
		catch (x) { return false; }
	}
	function labelControl(e) {
		try { return e instanceof HTMLLabelElement ? Object.getOwnPropertyDescriptor(HTMLLabelElement.prototype, "control").get.call(e) : null; }
		catch (x) { return null; }
	}
	function interactiveDescendant(e, label) {
		for (var n = e; n && n !== label; n = upComposed(n)) {
			var css = null; try { css = getComputedStyle(n); } catch (x) {}
			if (n.matches(actSel + ",input,select,textarea,[tabindex],[contenteditable],img[usemap],video[controls],audio[controls]") || (css && css.cursor === "pointer")) return true;
		}
		return false;
	}
	function nativeInteractiveDescendant(e, label) {
		for (var n = e; n && n !== label; n = upComposed(n)) {
			if (n.matches("a[href],audio[controls],button,details,embed,iframe,img[usemap],input:not([type=hidden]),label,select,textarea,video[controls]")) return true;
		}
		return false;
	}
	// The browser forwards a label click to its native associated control.
	// Judge that control, not potentially misleading text on the label. File
	// labels keep their chooser path; interactive descendants stay themselves.
	var lab = composedClosest(el, "label"), labelActionName = "";
	if (lab && kind !== "type") {
		var control = labelControl(lab);
		if (control && !fileInput(control) && !nativeInteractiveDescendant(el, lab)) {
			if (control.tagName.toLowerCase().indexOf("-") > 0) { out.reason = "the label activates a custom control that cannot be classified"; return out; }
			// CSS cursor, tabindex and ARIA roles do not suppress the browser's
			// label forwarding. Keep any such target's own action words as well.
			if (act) labelActionName = nameOf(act);
			t = control;
			if (control.matches(actSel)) act = control;
		} else if (control && fileInput(control) && (!act || act === lab) && !interactiveDescendant(el, lab)) { t = lab; }
	}
	for (var outer = t.parentElement; outer; outer = outer.parentElement) {
		if (outer.matches("button,a[href],input,summary,[role=button],[role=link],[onclick],[form],form")) {
			out.outer_action = true; break;
		}
	}
	tag = t.tagName.toLowerCase();
	var cs = null; try { cs = getComputedStyle(t); } catch (e) {}
	var role = (t.getAttribute("role") || "").toLowerCase();
	var type = (t.type || t.getAttribute("type") || "").toLowerCase();
	var chooser = fileInput(t) || (tag === "label" && fileInput(labelControl(t)));
	if (tag === "label") type = chooser ? "file" : "";
	var isEntry = tag === "textarea" || t.isContentEditable || role === "textbox" || role === "searchbox" || role === "combobox" ||
		(tag === "input" && !/^(checkbox|radio|button|submit|reset|image|file|hidden|range|color)$/.test(type));
	out.tag = tag; out.role = role; out.input_type = type; out.file_chooser = chooser;
	out.name = nameOf(t) + (labelActionName ? " " + labelActionName : "");
	out.actionable = !!act || (!isEntry && ((cs && cs.cursor === "pointer") || t.hasAttribute("tabindex")));
	out.entry = isEntry;
	out.composer = tag === "textarea" || !!t.isContentEditable || role === "textbox";
	out.native_entry = tag === "textarea" || !!t.isContentEditable ||
		(tag === "input" && !/^(checkbox|radio|button|submit|reset|image|file|hidden|range|color)$/.test(type));
	out.target_identity = identity(t);
	out.disclosure = tag === "summary" || t.hasAttribute("aria-expanded");
	out.native_toggle = tag === "summary" && t.parentElement && t.parentElement.tagName === "DETAILS" && t.parentElement.firstElementChild === t;
	if (tag === "a" && t.href) {
		out.href = abs(t.getAttribute("href") || t.href);
		var baseTarget = document.querySelector("base[target]");
		out.link_target = t.getAttribute("target") || (baseTarget ? baseTarget.getAttribute("target") : "") || "";
		out.link_rel = t.getAttribute("rel") || "";
		out.link_download = t.hasAttribute("download");
		out.link_ping = t.hasAttribute("ping");
	}
	var HF = HTMLFormElement.prototype, EP = Element.prototype;
	var env = {
		attr: function(e, n){ try { return EP.getAttribute.call(e, n); } catch (x) { return null; } },
		elements: function(f){ try { return Array.prototype.slice.call(Object.getOwnPropertyDescriptor(HF, "elements").get.call(f)); } catch (x) { return []; } },
		disabled: function(e){ try { return EP.matches.call(e, ":disabled"); } catch (x) { return !!e.disabled; } },
		text: function(e){ return e.innerText || e.textContent || ""; },
		formData: function(f, sub){ return sub ? new FormData(f, sub) : new FormData(f); },
		entries: function(fd){ var out = []; fd.forEach(function(v, k){ out.push([k, v]); }); return out; },
		isFile: function(v){ return typeof v !== "string"; },
		fileMeta: function(v){
			return {name:Object.getOwnPropertyDescriptor(File.prototype,"name").get.call(v),
				size:Object.getOwnPropertyDescriptor(Blob.prototype,"size").get.call(v),
				type:Object.getOwnPropertyDescriptor(Blob.prototype,"type").get.call(v),
				lastModified:Object.getOwnPropertyDescriptor(File.prototype,"lastModified").get.call(v)};
		},
		files: function(c){ return Array.prototype.slice.call(Object.getOwnPropertyDescriptor(HTMLInputElement.prototype,"files").get.call(c) || []); },
		inForm: function(f, c){ try { return Array.prototype.indexOf.call(Object.getOwnPropertyDescriptor(HF, "elements").get.call(f), c) >= 0; } catch (x) { return false; } },
		has: function(e, n){ try { return EP.hasAttribute.call(e, n); } catch (x) { return false; } },
		abs: abs,
		base: function(){ return location.href; }
	};
	var fi = inspectForm(env, t.form || composedClosest(t, "form"), t, deepActive(), (function(){
		var ty0 = (t.type || t.getAttribute("type") || "").toLowerCase(), r0 = (t.getAttribute("role") || "").toLowerCase();
		return t.tagName.toLowerCase() === "textarea" || t.isContentEditable || r0 === "textbox" || r0 === "searchbox" || r0 === "combobox" ||
			(t.tagName.toLowerCase() === "input" && !/^(checkbox|radio|button|submit|reset|image|file|hidden|range|color)$/.test(ty0));
	})(), MAXC);
	var form = t.form || composedClosest(t, "form");
	var attrSearch = /\bsearch\b/i.test((t.getAttribute("aria-label") || "") + " " + (t.id || "") + " " + (t.getAttribute("name") || ""));
	// Search only relaxes Enter, so it stays within the target's own tree.
	out.search = type === "search" || role === "searchbox" || attrSearch || !!(t.closest && t.closest("[role=search]"));
	if (form) {
		out.in_form = true;
		var formEls = env.elements(form);
		out.form_action = fi.action; out.form_method = fi.method; out.form_enctype = fi.enctype; out.form_target = fi.target; out.form_overrides = fi.overrides;
		out.form_has_submit = !!EP.querySelector.call(form, "button:not([type]),button[type=submit],input[type=submit],input[type=image]");
		if (env.attr(form, "role") === "search") out.search = true;
		var controls = 0;
		for (var i = 0; i < formEls.length; i++) { if ((formEls[i].type || "") !== "hidden") controls++; }
		if (tag === "select") out.auto_submit = t.hasAttribute("onchange") || (controls === 1 && !out.form_has_submit);
	} else if (tag === "select") { out.auto_submit = t.hasAttribute("onchange"); }
	var r = t.getBoundingClientRect();
	out.rect = {x: r.x, y: r.y, w: r.width, h: r.height, vw: window.innerWidth, vh: window.innerHeight};
	if (kind === "type") {
		out.editable = editField(el);
		var ety = attrOf(el, "type"), eac = attrOf(el, "autocomplete");
		out.sensitive = sensitiveField(ety, eac, attrOf(el, "name"), attrOf(el, "id"));
		if (selector) {
			var tcs = null; try { tcs = getComputedStyle(el); } catch (x) {}
			out.hidden = hiddenTarget(el, tcs);
		}
	}
	if (fi.bad) { out.reason = fi.bad; return out; }
	if (fi.oversized) { out.oversized = true; } else { out.content_hash = fi.digest; }
	out.form_files = fi.files;
	if (kind === "click") {
		// Left in this isolated world for the caller's CDP check; page script
		// cannot read it.
		var hosts = closedHostCandidates(el);
		if (hosts.length > MAX_HOSTS) { out.reason = "the target is nested too deeply to check for closed shadow roots"; return out; }
		globalThis.__citadelProbeHosts = {id: hostsID, hosts: hosts};
		out.closed_host_candidates = hosts.length;
	}
	out.resolved = true;
	return out;
})`

// InspectTarget describes the element the given action would act on, without
// acting. It is a read of the live page, refused while a human drives like any
// other scripted CDP action.
func (m *CobrowseSessionManager) InspectTarget(id string, p TargetProbe) (TargetInfo, error) {
	s, err := m.sessionForAction(id)
	if err != nil {
		return TargetInfo{}, err
	}
	b, cancel := newActionBudget()
	defer cancel()
	pn, err := s.pinActionCtx(b.op)
	if err != nil {
		return TargetInfo{}, err
	}
	c, err := openCDPConn(b.op, pn)
	if err != nil {
		return TargetInfo{}, err
	}
	defer c.Close()
	return inspectTargetCachedOn(c, p, func() error {
		if err := pn.verifyCtx(b.op); err != nil {
			return err
		}
		return s.driverFence(pn)
	}, &s.formWorld, fmt.Sprintf("%d/%s/%s", pn.port, pn.id, pn.ws))
}

type formWorldKey struct{ target, frame, loader string }

// Only the latest document is cached, so page churn cannot grow session state.
// The browser owns this named isolated world; a stale context is never used as
// a reason to fall back to the page world.
type formSnapshotWorld struct {
	mu  sync.Mutex
	key formWorldKey
	id  int
}

func (w *formSnapshotWorld) get(k formWorldKey) int {
	if w == nil || k.loader == "" {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.key == k {
		return w.id
	}
	return 0
}

func (w *formSnapshotWorld) set(k formWorldKey, id int) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.key, w.id = k, id
}

func (w *formSnapshotWorld) forget(k formWorldKey) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.key == k {
		w.id = 0
	}
}

// Read the snapshot in a browser-created isolated world. The entire probe uses
// the same DOM observation, avoiding a main-world/isolated-world merge race.
// Page code cannot replace File/Blob getters or the FormData constructor here.
func inspectTargetOn(c cdpCaller, p TargetProbe, fence func() error) (TargetInfo, error) {
	return inspectTargetCachedOn(c, p, fence, nil, "")
}

func inspectTargetCachedOn(c cdpCaller, p TargetProbe, fence func() error, cache *formSnapshotWorld, target string) (TargetInfo, error) {
	if err := fence(); err != nil {
		return TargetInfo{}, err
	}
	tree, err := c.Call("Page.getFrameTree", nil)
	if err != nil {
		return TargetInfo{}, err
	}
	if err := fence(); err != nil {
		return TargetInfo{}, err
	}
	frame := rootFrameID(tree)
	if frame == "" {
		return TargetInfo{}, ErrTargetChanged
	}
	topURL := ""
	if p.Frame != "" {
		if p.X != nil || p.Y != nil {
			return TargetInfo{}, fmt.Errorf("a target in an iframe needs a selector, not a point")
		}
		if err := validateActionFrame(p.Frame); err != nil {
			return TargetInfo{}, err
		}
		topURL, _ = frameURLFromTree(tree, frame)
		if frame, err = resolveExtractFrame(c, tree, p.Frame); err != nil {
			return TargetInfo{}, err
		}
	}
	loader := extractFrameLoader(tree, frame)
	key := formWorldKey{target: target, frame: frame, loader: loader}
	contextID := cache.get(key)
	if contextID == 0 {
		world, err := c.Call("Page.createIsolatedWorld", map[string]any{"frameId": frame, "worldName": "citadel-form-snapshot"})
		if err != nil {
			return TargetInfo{}, err
		}
		value, ok := world["executionContextId"].(float64)
		if !ok || value <= 0 || value != float64(int(value)) {
			return TargetInfo{}, ErrTargetChanged
		}
		contextID = int(value)
		cache.set(key, contextID)
	}
	if err := fence(); err != nil {
		return TargetInfo{}, err
	}
	var px, py any = nil, nil
	if p.X != nil && p.Y != nil {
		px, py = *p.X, *p.Y
	}
	pxj, _ := json.Marshal(px)
	pyj, _ := json.Marshal(py)
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return TargetInfo{}, err
	}
	hostsID := hex.EncodeToString(nonce[:])
	expr := fmt.Sprintf("%s(%s,%s,%s,%s,%s)", targetProbeScript,
		jsStringLiteral(p.Kind), jsStringLiteral(p.Selector), pxj, pyj, jsStringLiteral(hostsID))
	res, err := c.Call("Runtime.evaluate", map[string]any{"expression": expr, "contextId": contextID, "returnByValue": true, "awaitPromise": false})
	if err != nil {
		// Any failed evaluate can mean the cached isolated world is gone (a
		// navigation, a destroyed document, a rejected context). Refuse this
		// read and drop the context so the next probe recreates it; never retry
		// or fall back to the page world.
		cache.forget(key)
		return TargetInfo{}, err
	}
	if err := fence(); err != nil {
		return TargetInfo{}, err
	}
	if res["exceptionDetails"] != nil {
		return TargetInfo{}, fmt.Errorf("the form snapshot could not be read")
	}
	remote, _ := res["result"].(map[string]any)
	val, ok := remote["value"].(map[string]any)
	if !ok {
		return TargetInfo{}, fmt.Errorf("the form snapshot could not be read")
	}
	raw, err := json.Marshal(val)
	if err != nil {
		return TargetInfo{}, err
	}
	var info TargetInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return TargetInfo{}, err
	}
	var hosts struct {
		N int `json:"closed_host_candidates"`
	}
	if err := json.Unmarshal(raw, &hosts); err != nil {
		return TargetInfo{}, err
	}
	info.TopURL = topURL
	if info.Resolved && hosts.N > 0 {
		closed, err := closedShadowOnPath(c, contextID, hostsID, hosts.N, fence)
		if err != nil {
			return TargetInfo{}, err
		}
		if closed {
			return TargetInfo{PageURL: info.PageURL, Reason: "target is inside a closed shadow root"}, nil
		}
	}
	if info.Resolved {
		identity, ok := val["target_identity"].(float64)
		if !ok || identity <= 0 || loader == "" {
			return TargetInfo{}, ErrTargetChanged
		}
		info.LinkTarget, _ = val["link_target"].(string)
		info.LinkRel, _ = val["link_rel"].(string)
		info.LinkDownload, _ = val["link_download"].(bool)
		info.LinkPing, _ = val["link_ping"].(bool)
		info.ShadowUnsafe, _ = val["shadow_unsafe"].(bool)
		info.PlainLink, _ = val["plain_link"].(bool)
		info.GuardX, _ = val["hit_x"].(float64)
		info.GuardY, _ = val["hit_y"].(float64)
		_, hasX := val["hit_x"].(float64)
		_, hasY := val["hit_y"].(float64)
		info.GuardPoint = hasX && hasY
		info.OuterAction, _ = val["outer_action"].(bool)
		info.Disclosure, _ = val["disclosure"].(bool)
		info.NativeEntry, _ = val["native_entry"].(bool)
		info.NativeToggle, _ = val["native_toggle"].(bool)
		if p.Frame != "" {
			// The checks below read the top document, so a target in a frame
			// never qualifies as a safe link.
			info.LinkScript, info.ShadowUnsafe = true, true
		} else if p.Kind == "click" {
			// Page listeners are invisible from the isolated snapshot world. A
			// failed or incomplete CDP inspection never licenses a safe click.
			info.LinkScript = !pageListenersAllowed(c)
			if info.PlainLink && (!info.GuardPoint || !pointIsLightDOM(c, contextID, info.GuardX, info.GuardY)) {
				info.ShadowUnsafe = true
			}
		}
		if err := fence(); err != nil {
			return TargetInfo{}, err
		}
		hashedInfo := info
		hashedInfo.Rect = TargetRect{}
		bound, err := json.Marshal(struct {
			Target       string
			Frame        string
			Loader       string
			ContextID    int
			Element      float64
			Probe        TargetProbe
			Info         TargetInfo
			LinkTarget   string
			LinkRel      string
			LinkDownload bool
			LinkPing     bool
			LinkScript   bool
			ShadowUnsafe bool
			PlainLink    bool
			GuardX       float64
			GuardY       float64
			GuardPoint   bool
			OuterAction  bool
			Disclosure   bool
			NativeEntry  bool
			NativeToggle bool
		}{target, frame, loader, contextID, identity, p, hashedInfo, info.LinkTarget, info.LinkRel, info.LinkDownload, info.LinkPing, info.LinkScript, info.ShadowUnsafe, info.PlainLink, info.GuardX, info.GuardY, info.GuardPoint, info.OuterAction, info.Disclosure, info.NativeEntry, info.NativeToggle})
		if err != nil {
			return TargetInfo{}, err
		}
		digest := sha256.Sum256(bound)
		info.GuardToken = hex.EncodeToString(digest[:])
	}
	return info, nil
}

// pointIsLightDOM checks the browser's hit target against the isolated-world
// hit. CDP can see closed author shadow roots that elementFromPoint hides.
// Any mismatch or unreadable node withholds the remote safe assertion.
func pointIsLightDOM(c cdpCaller, contextID int, x, y float64) bool {
	point, err := c.Call("DOM.getNodeForLocation", map[string]any{
		"x": int(x), "y": int(y), "includeUserAgentShadowDOM": false,
	})
	if err != nil {
		return false
	}
	backendID, ok := point["backendNodeId"].(float64)
	if !ok || backendID <= 0 {
		return false
	}
	resolved, err := c.Call("DOM.resolveNode", map[string]any{
		"backendNodeId": int(backendID), "executionContextId": contextID,
	})
	if err != nil {
		return false
	}
	obj, _ := resolved["object"].(map[string]any)
	id, _ := obj["objectId"].(string)
	if id == "" {
		return false
	}
	result, err := c.Call("Runtime.callFunctionOn", map[string]any{
		"objectId": id,
		"functionDeclaration": `function(x, y) {
			let hit = document.elementFromPoint(x, y);
			while (hit && hit.shadowRoot) {
				const inner = hit.shadowRoot.elementFromPoint(x, y);
				if (!inner || inner === hit) break;
				hit = inner;
			}
			const node = this.nodeType === 3 ? this.parentElement : this;
			if (node !== hit) return false;
			for (let n = node; n; n = n.assignedSlot || n.parentNode || n.host) {
				if (n instanceof ShadowRoot || n.shadowRoot) return false;
			}
			return true;
		}`,
		"arguments":     []any{map[string]any{"value": x}, map[string]any{"value": y}},
		"returnByValue": true,
	})
	if err != nil || result["exceptionDetails"] != nil {
		return false
	}
	v, _ := result["result"].(map[string]any)
	safe, _ := v["value"].(bool)
	if !safe {
		return false
	}
	// A light-DOM child can be slotted through a closed shadow root, which
	// JavaScript cannot observe. CDP exposes a host's closed shadowRoots.
	for depth := 0; depth < 32; depth++ {
		desc, err := c.Call("DOM.describeNode", map[string]any{"objectId": id, "depth": 1, "pierce": true})
		if err != nil {
			return false
		}
		node, ok := desc["node"].(map[string]any)
		if !ok {
			return false
		}
		if roots, ok := node["shadowRoots"].([]any); ok && len(roots) > 0 {
			return false
		}
		parent, err := c.Call("Runtime.callFunctionOn", map[string]any{
			"objectId": id, "functionDeclaration": "function(){ return this.parentElement; }", "returnByValue": false,
		})
		if err != nil || parent["exceptionDetails"] != nil {
			return false
		}
		parentObject, ok := parent["result"].(map[string]any)
		if !ok {
			return false
		}
		if parentObject["subtype"] == "null" {
			return true
		}
		id, _ = parentObject["objectId"].(string)
		if id == "" {
			return false
		}
	}
	return false
}

// pageListenersAllowed asks CDP for listeners in the page's world.
// Inspecting the document with an unbounded subtree depth also covers
// delegated handlers on ancestors. Any protocol ambiguity withholds safety.
func pageListenersAllowed(c cdpCaller) bool {
	root, err := c.Call("DOM.getDocument", map[string]any{"depth": 0, "pierce": true})
	if err != nil {
		return false
	}
	doc, _ := root["root"].(map[string]any)
	nodeID, ok := doc["nodeId"].(float64)
	if !ok || nodeID <= 0 {
		return false
	}
	resolved, err := c.Call("DOM.resolveNode", map[string]any{"nodeId": int(nodeID)})
	if err != nil {
		return false
	}
	docObject, _ := resolved["object"].(map[string]any)
	docID, _ := docObject["objectId"].(string)
	if docID == "" {
		return false
	}
	if !objectListenersAllowed(c, docID, -1) {
		return false
	}
	// Top-level this is the main-world Window even if page code rebinds the
	// writable globalThis property.
	win, err := c.Call("Runtime.evaluate", map[string]any{"expression": "this", "returnByValue": false})
	if err != nil {
		return false
	}
	winObject, _ := win["result"].(map[string]any)
	winID, _ := winObject["objectId"].(string)
	winClass, _ := winObject["className"].(string)
	if winID == "" || winClass != "Window" || !objectListenersAllowed(c, winID, 0) {
		return false
	}
	// Navigation can intercept an otherwise plain anchor. Obtain its native
	// object in the page world, then inspect that object's page-world listeners.
	// The page can replace window.navigation, so any ambiguity withholds safety.
	navigationID, ok := nativeNavigationID(c, winID)
	return ok && objectListenersAllowed(c, navigationID, 0)
}

// nativeNavigationID returns the main-world Navigation object only when it
// comes from the native navigation getter. Window is a [Global] interface, so
// current Chrome keeps navigation as an own accessor on the window object.
// V8's inspector does not expose that native getter: it calls the getter
// itself (no page JavaScript runs) and reports the result as the property's
// value, and only native accessors are listed that way when
// accessorPropertiesOnly is set. Page code can only add a data property (left
// out of that listing) or a JavaScript accessor (reported with a get whose
// description is not the native one); both withhold safety. If the window
// has no own navigation property at all, the getter on Window's prototype is
// checked instead.
func nativeNavigationID(c cdpCaller, winID string) (string, bool) {
	_, accessors, ok := ownPropertyList(c, winID, true)
	if !ok {
		return "", false
	}
	property, found, ok := findNavigationProperty(accessors)
	if !ok {
		return "", false
	}
	var getter map[string]any
	if found {
		if value, isValue := property["value"].(map[string]any); isValue {
			// V8 already invoked the native getter for this listing. Use its
			// result directly, so a page timer cannot swap the property
			// between this check and a second read.
			if property["get"] != nil {
				return "", false
			}
			return navigationObjectID(value)
		}
		getter, _ = property["get"].(map[string]any)
	} else {
		// A data property is absent from the accessor listing, so confirm
		// the window has no own navigation property before looking at the
		// prototype.
		windowProperties, all, ok := ownPropertyList(c, winID, false)
		if !ok {
			return "", false
		}
		if _, present, ok := findNavigationProperty(all); !ok || present {
			return "", false
		}
		getter, ok = prototypeNavigationGetter(c, windowProperties)
		if !ok {
			return "", false
		}
	}
	if !nativeNavigationGetter(getter) {
		return "", false
	}
	navigation, err := c.Call("Runtime.callFunctionOn", map[string]any{
		"objectId": winID, "functionDeclaration": "function(){ return this.navigation; }", "returnByValue": false,
	})
	if err != nil || navigation["exceptionDetails"] != nil {
		return "", false
	}
	result, _ := navigation["result"].(map[string]any)
	return navigationObjectID(result)
}

// ownPropertyList returns an object's own properties as reported by CDP,
// optionally limited to accessors, along with the raw response.
func ownPropertyList(c cdpCaller, objectID string, accessorsOnly bool) (map[string]any, []any, bool) {
	params := map[string]any{"objectId": objectID, "ownProperties": true}
	if accessorsOnly {
		params["accessorPropertiesOnly"] = true
	}
	properties, err := c.Call("Runtime.getProperties", params)
	if err != nil || properties["exceptionDetails"] != nil {
		return nil, nil, false
	}
	items, ok := properties["result"].([]any)
	return properties, items, ok
}

func navigationObjectID(result map[string]any) (string, bool) {
	id, _ := result["objectId"].(string)
	if result["type"] != "object" || result["className"] != "Navigation" || id == "" {
		return "", false
	}
	return id, true
}

// findNavigationProperty finds the navigation entry in a CDP property list.
// found reports whether it is present; ok is false for a malformed list or a
// duplicate entry.
func findNavigationProperty(items []any) (property map[string]any, found, ok bool) {
	for _, item := range items {
		entry, ok := item.(map[string]any)
		name, named := entry["name"].(string)
		if !ok || !named {
			return nil, false, false
		}
		if name != "navigation" {
			continue
		}
		if found {
			return nil, false, false
		}
		property, found = entry, true
	}
	return property, found, true
}

// prototypeNavigationGetter reads the navigation accessor from the window's
// single [[Prototype]]. A data property there withholds safety.
func prototypeNavigationGetter(c cdpCaller, windowProperties map[string]any) (map[string]any, bool) {
	internals, ok := windowProperties["internalProperties"].([]any)
	if !ok {
		return nil, false
	}
	var protoID string
	for _, item := range internals {
		property, ok := item.(map[string]any)
		if !ok {
			return nil, false
		}
		if property["name"] == "[[Prototype]]" {
			if protoID != "" {
				return nil, false
			}
			value, _ := property["value"].(map[string]any)
			protoID, _ = value["objectId"].(string)
		}
	}
	if protoID == "" {
		return nil, false
	}
	_, items, ok := ownPropertyList(c, protoID, false)
	if !ok {
		return nil, false
	}
	property, found, ok := findNavigationProperty(items)
	if !ok || !found || property["value"] != nil {
		return nil, false
	}
	getter, _ := property["get"].(map[string]any)
	return getter, getter != nil
}

// nativeNavigationGetter reports whether a CDP getter descriptor is V8's
// native navigation getter. Page code cannot produce this description: a
// page-defined getter describes its own source, and a bound function has no
// "get navigation" name.
func nativeNavigationGetter(getter map[string]any) bool {
	id, _ := getter["objectId"].(string)
	return getter["type"] == "function" && getter["className"] == "Function" && id != "" &&
		getter["description"] == "function get navigation() { [native code] }"
}

var inertPageEvents = map[string]bool{
	"load": true, "error": true, "DOMContentLoaded": true, "readystatechange": true,
	"beforeunload": true, "unload": true, "pagehide": true, "pageshow": true,
	"visibilitychange": true, "resize": true, "scroll": true, "message": true,
	"storage": true, "online": true, "offline": true,
}

func objectListenersAllowed(c cdpCaller, objectID string, depth int) bool {
	result, err := c.Call("DOMDebugger.getEventListeners", map[string]any{
		"objectId": objectID, "depth": depth, "pierce": true,
	})
	if err != nil {
		return false
	}
	listeners, ok := result["listeners"].([]any)
	if !ok {
		return false
	}
	for _, item := range listeners {
		listener, ok := item.(map[string]any)
		if !ok {
			return false
		}
		kind, ok := listener["type"].(string)
		if !ok || !inertPageEvents[kind] {
			return false
		}
	}
	return true
}

// closedShadowOnPath asks the browser whether any element the probe left in
// its isolated world hosts a shadow root page script cannot see. A light
// element slotted into a closed root renders inside it, and a click on it
// activates whatever the closed tree wraps the slot in (a link, a button), so
// such a target is reported unresolved. Any failed or unexpected read is an
// error: the action is refused, never assumed harmless.
func closedShadowOnPath(c cdpCaller, contextID int, hostsID string, want int, fence func() error) (bool, error) {
	const group = "citadel-probe-hosts"
	unreadable := fmt.Errorf("the shadow roots around the target could not be read")
	defer func() { _, _ = c.Call("Runtime.releaseObjectGroup", map[string]any{"objectGroup": group}) }()
	res, err := c.Call("Runtime.evaluate", map[string]any{
		"expression": fmt.Sprintf("(function(id){var s = globalThis.__citadelProbeHosts; globalThis.__citadelProbeHosts = null; return (s && s.id === id) ? s.hosts : null;})(%s)", jsStringLiteral(hostsID)),
		"contextId":  contextID, "returnByValue": false, "objectGroup": group,
	})
	if err != nil {
		return false, err
	}
	if err := fence(); err != nil {
		return false, err
	}
	remote, _ := res["result"].(map[string]any)
	arrayID, _ := remote["objectId"].(string)
	if res["exceptionDetails"] != nil || arrayID == "" {
		return false, unreadable
	}
	props, err := c.Call("Runtime.getProperties", map[string]any{"objectId": arrayID, "ownProperties": true})
	if err != nil {
		return false, err
	}
	if err := fence(); err != nil {
		return false, err
	}
	list, _ := props["result"].([]any)
	var ids []string
	for _, item := range list {
		prop, _ := item.(map[string]any)
		name, _ := prop["name"].(string)
		if _, err := strconv.Atoi(name); err != nil {
			continue // length and other non-index properties
		}
		value, _ := prop["value"].(map[string]any)
		id, _ := value["objectId"].(string)
		if id == "" {
			return false, unreadable
		}
		ids = append(ids, id)
	}
	if len(ids) != want {
		return false, unreadable
	}
	closed := false
	for _, id := range ids {
		d, err := c.Call("DOM.describeNode", map[string]any{"objectId": id})
		if err != nil {
			return false, err
		}
		node, ok := d["node"].(map[string]any)
		if !ok {
			return false, unreadable
		}
		roots, _ := node["shadowRoots"].([]any)
		for _, r := range roots {
			root, _ := r.(map[string]any)
			// The probe only listed elements with no open root, so anything
			// but the browser's own controls is a root it could not read.
			if kind, _ := root["shadowRootType"].(string); kind != "user-agent" {
				closed = true
			}
		}
		if closed {
			break
		}
	}
	if err := fence(); err != nil {
		return false, err
	}
	return closed, nil
}
