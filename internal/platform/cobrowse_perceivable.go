package platform

// perceivableTextScript defines, for an isolated-world page read, which text a
// person looking at the page could see (citadel-cli#2518 sets the rules). It
// fails closed: SVG text and text on a background image, or under a filter,
// mask, clip path or 3D transform, is treated as hidden, because its contrast
// or extent cannot be proven.
// It cannot see text covered by another element.
//
// perceivable.text(node) returns the visible part of a text node, or "" and
// counts the node in perceivable.dropped. Page getters are taken from the
// prototypes, since a named form control shadows properties even here.
const perceivableTextScript = `
var perceivable = (function(){
  function getter(proto, name) {
    var g = Object.getOwnPropertyDescriptor(proto, name).get;
    return function(o){ return g.call(o); };
  }
  var DP = Document.prototype, NP = Node.prototype, EP = Element.prototype;
  var parentOf = getter(NP, "parentNode"), kids = getter(NP, "childNodes"), shadowOf = getter(EP, "shadowRoot");
  var typeOf = getter(NP, "nodeType"), nsOf = getter(EP, "namespaceURI"), SVG = "http://www.w3.org/2000/svg";
  var slotOfEl = getter(EP, "assignedSlot"), slotOfText = getter(Text.prototype, "assignedSlot");
  var html = getter(DP, "documentElement")(document), body = getter(DP, "body")(document);
  var rectOf = function(e){ return EP.getBoundingClientRect.call(e); };
  var api = {dropped: 0, parentOf: parentOf, kids: kids, shadowOf: shadowOf, rectOf: rectOf, html: html};

  // flatParent is the parent in the rendered (composed) tree.
  function flatParent(n) {
    var p = (n.nodeType === 1 ? slotOfEl(n) : slotOfText(n)) || parentOf(n);
    if (p && typeOf(p) === 11) p = p.host || null;
    return p && typeOf(p) === 1 ? p : null;
  }
  // Colors go through a canvas pixel so every CSS color space is read alike.
  var pixel = new OffscreenCanvas(1, 1).getContext("2d", {willReadFrequently: true}), colors = new Map();
  function color(s) {
    if (!colors.has(s)) {
      pixel.clearRect(0, 0, 1, 1); pixel.fillStyle = s; pixel.fillRect(0, 0, 1, 1);
      var d = pixel.getImageData(0, 0, 1, 1).data;
      colors.set(s, [d[0], d[1], d[2], d[3] / 255]);
    }
    return colors.get(s);
  }
  function luminance(c) {
    var v = c.map(function(x){ x /= 255; return x <= 0.04045 ? x / 12.92 : Math.pow((x + 0.055) / 1.055, 2.4); });
    return 0.2126*v[0] + 0.7152*v[1] + 0.0722*v[2];
  }
  function over(top, a, under) { return under.map(function(u, i){ return top[i]*a + u*(1-a); }); }

  var hs = getComputedStyle(html);
  // The overflow of the root (or of body, when the root has none) belongs to
  // the viewport: a page that cannot scroll shows only the current view.
  var scroller = hs.overflowX === "visible" && hs.overflowY === "visible" && body ? body : html;
  var vs = getComputedStyle(scroller), fixedX = /hidden|clip/.test(vs.overflowX), fixedY = /hidden|clip/.test(vs.overflowY);
  var docW = Math.max(getter(EP, "scrollWidth")(html), innerWidth), docH = Math.max(getter(EP, "scrollHeight")(html), innerHeight);
  var startX = hs.direction === "rtl" ? innerWidth - docW : 0;
  var page = {
    l: fixedX ? 0 : startX - scrollX, r: fixedX ? innerWidth : startX + docW - scrollX,
    t: fixedY ? 0 : -scrollY, b: fixedY ? innerHeight : docH - scrollY
  };
  function meet(a, b) { return {l: Math.max(a.l, b.l), t: Math.max(a.t, b.t), r: Math.min(a.r, b.r), b: Math.min(a.b, b.b)}; }
  var view = {l: 0, t: 0, r: innerWidth, b: innerHeight};
  // A 3D transform can turn a box's back to the viewer or put it behind the
  // camera. The browser reports a flat one, such as translateZ(0), as matrix().
  function is3D(cs) {
    return /^matrix3d/.test(cs.transform) || (cs.rotate || "none").indexOf(" ") >= 0 || (cs.scale || "none").split(" ").length > 2;
  }
  function box(r) { return {l: r.left, t: r.top, r: r.right, b: r.bottom}; }

  // info holds what an element and its rendered ancestors do to its content.
  var infos = new Map();
  function info(e) {
    var chain = [];
    for (var x = e; x && !infos.has(x); x = flatParent(x)) chain.push(x);
    for (var n = chain.length - 1; n >= 0; n--) {
      var el = chain[n], up = infos.get(flatParent(el)) || {dead: false, opacity: 1, clip: page, layer: null, inks: [], unproven: false};
      var cs = getComputedStyle(el), rect = box(rectOf(el));
      var it = {cs: cs, dead: up.dead, opacity: up.opacity * Number(cs.opacity), clip: up.clip, layer: up.layer, inks: up.inks, unproven: up.unproven};
      if (cs.display === "none" || cs.contentVisibility === "hidden" || it.opacity < 0.1 ||
          cs.clipPath !== "none" || cs.clip !== "auto" || (cs.maskImage || "none") !== "none" || cs.mixBlendMode !== "normal" ||
          /opacity|brightness|contrast|invert|blur/.test(cs.filter) || is3D(cs)) it.dead = true;
      // checkVisibility also sees ancestors inside closed shadow roots.
      if (cs.display !== "contents" && !el.checkVisibility({checkOpacity: true, opacityProperty: true})) it.dead = true;
      // Scrolling the page never brings a fixed box into view.
      if (cs.position === "fixed" && cs.display !== "contents") it.clip = meet(up.clip, view);
      if (el !== html && el !== scroller && cs.display !== "contents" && cs.display !== "inline") {
        var cut = {l: -Infinity, t: -Infinity, r: Infinity, b: Infinity};
        if (cs.overflowX !== "visible") { cut.l = rect.l; cut.r = rect.r; }
        if (cs.overflowY !== "visible") { cut.t = rect.t; cut.b = rect.b; }
        it.clip = meet(it.clip, cut);
      }
      var bg = color(cs.backgroundColor), image = cs.backgroundImage !== "none";
      // ::first-line restyles text that inherits from this block. Which words it
      // covers is not known here, so all of them must be readable in its color.
      var line = cs.display !== "inline" && cs.display !== "contents" ? getComputedStyle(el, "::first-line") : null;
      if (line && line.color) {
        var ink = line.webkitTextFillColor || line.color;
        if (ink !== (cs.webkitTextFillColor || cs.color)) it.inks = up.inks.concat([ink]);
        if (parseFloat(line.fontSize) < 4 || line.backgroundImage !== "none" || color(line.backgroundColor)[3] > 0) it.unproven = true;
      }
      if (nsOf(el) === SVG) {
        // CSS backgrounds are not painted inside an SVG, but its shapes are.
        if (el.localName === "svg") it.layer = {under: up.layer, rect: rect, color: bg, alpha: 0, image: true};
      } else if (cs.display !== "contents" && (image || bg[3] > 0))
        it.layer = {under: up.layer, rect: el === html ? null : rect, color: bg, alpha: bg[3] * it.opacity, image: image};
      infos.set(el, it);
    }
    return infos.get(e);
  }
  // contrastOK compares the text color with the background actually painted
  // under r. A layer that covers only part of the text proves nothing.
  function contrastOK(it, r) {
    var layers = [], bg = [255, 255, 255];
    for (var l = it.layer; l; l = l.under) {
      if (l.rect) {
        var m = meet(l.rect, r);
        if (m.r <= m.l || m.b <= m.t) continue;
        if (l.rect.l > r.l+2 || l.rect.t > r.t+2 || l.rect.r < r.r-2 || l.rect.b < r.b-2) return false;
      }
      if (l.image) return false;
      layers.push(l);
      if (l.alpha > 0.99) break;
    }
    while (layers.length) { var top = layers.pop(); bg = over(top.color, top.alpha, bg); }
    return [it.cs.webkitTextFillColor || it.cs.color].concat(it.inks).every(function(ink) {
      var fg = color(ink), a = luminance(over(fg, fg[3] * it.opacity, bg)), b = luminance(bg);
      return (Math.max(a, b)+0.05) / (Math.min(a, b)+0.05) >= 1.5;
    });
  }
  // shown is how much of r survives clipping: 0 none, 1 part, 2 (nearly) all.
  function shown(it, r) {
    var w = r.r-r.l, h = r.b-r.t, m = meet(r, it.clip);
    if (w <= 0 || h < 3 || m.r-m.l < 1 || m.b-m.t < Math.max(3, h/2)) return 0;
    return m.r-m.l >= w-2 ? 2 : 1;
  }
  function styled(it) {
    return !it.dead && !it.unproven && it.cs.visibility === "visible" && parseFloat(it.cs.fontSize) >= 4 &&
      (it.cs.webkitTextSecurity || "none") === "none";
  }
  function rects(n, from, to) {
    var range = new Range();
    range.setStart(n, from); range.setEnd(n, to);
    return Array.prototype.map.call(range.getClientRects(), box).filter(function(r){ return r.r > r.l && r.b > r.t; });
  }
  api.info = info;
  // box reports whether the element itself occupies visible space.
  api.box = function(e) {
    var it = info(e);
    return !it.dead && it.cs.visibility === "visible" && shown(it, box(rectOf(e))) > 0;
  };
  // label reports whether text the browser draws inside e (a button's value)
  // is readable.
  api.label = function(e) { var it = info(e); return api.box(e) && styled(it) && contrastOK(it, box(rectOf(e))); };
  api.text = function(n) {
    var value = String(n.nodeValue || "");
    if (!/\S/.test(value)) return value;
    var p = flatParent(n), it = p && info(p), out = "", all = true, any = false;
    // SVG text is painted with fill and stroke over shapes this does not read.
    if (it && styled(it) && nsOf(p) !== SVG) {
      rects(n, 0, value.length).forEach(function(r) {
        var s = shown(it, r);
        if (s) any = true;
        if (s !== 2 || !contrastOK(it, r)) all = false;
      });
      if (any) {
        if (all) return value;
        // Keep only the words that are on screen and readable in full.
        var word = /\S+/g, m, left = 2000;
        while ((m = word.exec(value)) && left-- > 0) {
          var parts = rects(n, m.index, m.index + m[0].length);
          var ok = parts.length > 0 && parts.every(function(r) {
            var c = meet(r, it.clip);
            return shown(it, r) && c.r-c.l >= (r.r-r.l)/2 && contrastOK(it, r);
          });
          if (ok) out += m[0] + " ";
        }
      }
    }
    api.dropped++;
    return out;
  };
  return api;
})();
`
