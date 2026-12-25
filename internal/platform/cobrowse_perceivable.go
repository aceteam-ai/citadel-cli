package platform

// perceivableTextScript defines, for an isolated-world page read, which text a
// person looking at the page could see (citadel-cli#2518 sets the rules). It
// fails closed: text counts only when every effect on it is one this script can
// account for. SVG text and text under a filter, mask, clip path, rotation, 3D
// transform, paint containment or text stroke is withheld. A background is
// trusted only where it is certainly painted; where it may or may not be, the
// text must be readable both with and without it, and one of unknown color (an
// image, a thick border, an inset shadow) proves nothing.
// It cannot see text covered by another element or drawn by a page font whose
// glyphs do not look like their characters.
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
      // A color the canvas cannot parse leaves fillStyle alone. NaN then fails
      // every contrast check.
      pixel.fillStyle = "#000"; pixel.fillStyle = s;
      var first = pixel.fillStyle;
      pixel.fillStyle = "#fff"; pixel.fillStyle = s;
      pixel.clearRect(0, 0, 1, 1); pixel.fillRect(0, 0, 1, 1);
      var d = pixel.getImageData(0, 0, 1, 1).data;
      colors.set(s, first === pixel.fillStyle ? [d[0], d[1], d[2], d[3] / 255] : [NaN, NaN, NaN, NaN]);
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
    return /^matrix3d/.test(cs.transform) || (cs.rotate || "none").indexOf(" ") >= 0 || (cs.scale || "none").split(" ").length > 2 ||
      (cs.translate || "none").split(" ").length > 2;
  }
  // unsure lists effects that can hide text or move it off the boxes read here.
  function unsure(cs) {
    var m = /^matrix\(([^)]*)\)/.exec(cs.transform), v = m ? m[1].split(",").map(Number) : [1, 0, 0, 1];
    var none = function(x){ return !x || x === "none"; }, px = parseFloat;
    return !none(cs.filter) || !none(cs.rotate) || Math.abs(v[1]) > 1e-3 || Math.abs(v[2]) > 1e-3 || !none(cs.offsetPath) ||
      !none(cs.webkitMaskBoxImageSource) || !none(cs.borderShape) || /paint|strict|content/.test(cs.contain) ||
      // Behind its own ancestors' backgrounds.
      px(cs.zIndex) < 0 ||
      // Lines painted over the text.
      (cs.outlineStyle !== "none" && (px(cs.outlineWidth) > 4 || px(cs.outlineOffset) < 0)) ||
      (cs.textDecorationLine !== "none" && !/^(auto|from-font)$/.test(cs.textDecorationThickness) && !(px(cs.textDecorationThickness) <= px(cs.fontSize) / 4));
  }
  function box(r) { return {l: r.left, t: r.top, r: r.right, b: r.bottom}; }

  // The browser paints white or, in a dark color scheme, #121212 under the page.
  // A meta tag can choose the scheme too, without showing in the computed style.
  var scheme = hs.colorScheme || "normal", dark = /\bdark\b/.test(scheme), light = /\blight\b/.test(scheme);
  var meta = DP.querySelectorAll.call(document, "meta[name='color-scheme' i]").length > 0;
  var base = scheme === "normal" && meta ? [[255, 255, 255], [18, 18, 18]] :
    dark && (!light || matchMedia("(prefers-color-scheme: dark)").matches) ? [[18, 18, 18]] : [[255, 255, 255]];

  function hasBackground(cs) { return cs.backgroundImage !== "none" || color(cs.backgroundColor)[3] !== 0; }
  // The root's background, or else body's, covers the whole canvas and not the
  // box of its element.
  var bs = body ? getComputedStyle(body) : null, source = hasBackground(hs) ? html : bs && hasBackground(bs) ? body : null, canvas = null;
  if (source) {
    var ss = source === html ? hs : bs, ground = color(ss.backgroundColor);
    canvas = {under: null, color: ground, alpha: ground[3], image: ss.backgroundImage !== "none",
      sure: [hs, bs || hs].every(function(c){ return (c.contain || "none") === "none" && c.visibility === "visible" && c.opacity === "1" && /^(block|flex|grid|flow-root)$/.test(c.display); })};
  }

  var widthOf = getter(HTMLElement.prototype, "offsetWidth"), heightOf = getter(HTMLElement.prototype, "offsetHeight");
  var SIDES = ["Top", "Right", "Bottom", "Left"];
  // padding returns the padding boxes of e, one per line or column it is split
  // over, with corner radii. ok is false when a corner cannot be read.
  function padding(e, cs, rect) {
    var plain = e instanceof HTMLElement, w = plain && widthOf(e), h = plain && heightOf(e);
    var sx = w ? (rect.r-rect.l)/w : 1, sy = h ? (rect.b-rect.t)/h : 1, ok = plain;
    var b = SIDES.map(function(s, i){ return parseFloat(cs["border"+s+"Width"]) * (i % 2 ? sx : sy); });
    var corners = ["TopLeft", "TopRight", "BottomRight", "BottomLeft"].map(function(c){ return cs["border"+c+"Radius"].split(" "); });
    var square = corners.every(function(c){ return c.every(function(v){ return parseFloat(v) === 0; }); });
    if (!square && !/^((round|superellipse\(1\)) ?)+$/.test(cs.cornerShape || "round")) ok = false;
    return {ok: ok, boxes: Array.prototype.map.call(EP.getClientRects.call(e), function(q) {
      var o = box(q), W = o.r-o.l, H = o.b-o.t, f = 1;
      var rad = square ? null : corners.map(function(c) {
        var y = c[1] || c[0];
        if (!/^[\d.e+-]+(px|%)$/.test(c[0]) || !/^[\d.e+-]+(px|%)$/.test(y)) ok = false;
        return [parseFloat(c[0]) * (/%$/.test(c[0]) ? W/100 : sx), parseFloat(y) * (/%$/.test(y) ? H/100 : sy)];
      });
      if (rad) {
        // Radii that do not fit are scaled down together.
        [[W, 0, 1, 0], [W, 3, 2, 0], [H, 0, 3, 1], [H, 1, 2, 1]].forEach(function(p) {
          var sum = rad[p[1]][p[3]] + rad[p[2]][p[3]];
          if (sum > p[0]) f = Math.min(f, p[0]/sum);
        });
        rad = rad.map(function(c, i){ return [Math.max(0, c[0]*f - b[i === 0 || i === 3 ? 3 : 1]), Math.max(0, c[1]*f - b[i < 2 ? 0 : 2])]; });
      }
      return {l: o.l+b[3], t: o.t+b[0], r: o.r-b[1], b: o.b-b[2], rad: rad, outer: o};
    }), get sure(){ return ok; }};
  }
  // within reports whether r, less a small tolerance, is inside the rounded box.
  function within(p, r) {
    var dx = Math.min(2, (r.r-r.l)/2), dy = Math.min(2, (r.b-r.t)/2);
    var q = {l: r.l+dx, t: r.t+dy, r: r.r-dx, b: r.b-dy};
    if (q.l < p.l || q.t < p.t || q.r > p.r || q.b > p.b) return false;
    return !p.rad || p.rad.every(function(c, i) {
      var left = i === 0 || i === 3, top = i < 2;
      var x = left ? p.l+c[0]-q.l : q.r-(p.r-c[0]), y = top ? p.t+c[1]-q.t : q.b-(p.b-c[1]);
      return x <= 0 || y <= 0 || (x*x)/(c[0]*c[0]) + (y*y)/(c[1]*c[1]) <= 1;
    });
  }
  function touch(a, b) { var m = meet(a, b); return m.r > m.l && m.b > m.t; }

  // layerOf describes what e paints under its content, or returns up.
  function layerOf(e, cs, rect, opacity, up) {
    if (cs.visibility !== "visible") return up;
    var bg = e === source ? [0, 0, 0, 0] : color(cs.backgroundColor), shadow = cs.boxShadow || "none";
    var unknown = (e !== source && cs.backgroundImage !== "none") || cs.borderImageSource !== "none" || / inset/.test(shadow);
    if ((cs.backdropFilter || "none") !== "none" && !(bg[3] > 0.99)) unknown = true;
    var border = SIDES.some(function(s){ return cs["border"+s+"Style"] !== "none" && parseFloat(cs["border"+s+"Width"]) > 2 && color(cs["border"+s+"Color"])[3] !== 0; });
    if (bg[3] === 0 && !unknown && !border && shadow === "none") return up;
    var pad = padding(e, cs, rect), reach = 0;
    if (shadow !== "none") (shadow.match(/-?[\d.]+px/g) || []).forEach(function(v){ reach += Math.abs(parseFloat(v)); });
    // These boxes do not paint their whole area.
    var partial = cs.backgroundClip !== "border-box" || e.localName === "fieldset" || (cs.display === "table-cell" && cs.emptyCells === "hide") ||
      (/^table-(row|header|footer|column)/.test(cs.display) && cs.borderCollapse !== "collapse" && cs.borderSpacing.split(" ").some(function(v){ return parseFloat(v) > 4; }));
    return {under: up, color: bg, alpha: bg[3] * opacity, image: unknown, sure: pad.sure && !partial, boxes: pad.boxes, border: border, reach: reach};
  }

  // info holds what an element and its rendered ancestors do to its content.
  var infos = new Map();
  function info(e) {
    var chain = [];
    for (var x = e; x && !infos.has(x); x = flatParent(x)) chain.push(x);
    for (var n = chain.length - 1; n >= 0; n--) {
      var el = chain[n], up = infos.get(flatParent(el)) || {dead: false, opacity: 1, clip: page, layer: canvas, inks: [], rounds: [], unproven: false};
      var cs = getComputedStyle(el), rect = box(rectOf(el));
      var it = {cs: cs, dead: up.dead, opacity: up.opacity * Number(cs.opacity), clip: up.clip, layer: up.layer, inks: up.inks, rounds: up.rounds, unproven: up.unproven || unsure(cs)};
      if (cs.display === "none" || cs.contentVisibility === "hidden" || it.opacity < 0.1 ||
          cs.clipPath !== "none" || cs.clip !== "auto" || (cs.maskImage || "none") !== "none" || cs.mixBlendMode !== "normal" ||
          /opacity|brightness|contrast|invert|blur/.test(cs.filter) || is3D(cs)) it.dead = true;
      // checkVisibility also sees ancestors inside closed shadow roots.
      if (cs.display !== "contents" && !el.checkVisibility({checkOpacity: true, opacityProperty: true})) it.dead = true;
      // Scrolling the page never brings a fixed box into view.
      if (cs.position === "fixed" && cs.display !== "contents") it.clip = meet(up.clip, view);
      if (el !== html && el !== scroller && cs.display !== "contents" && cs.display !== "inline") {
        var cut = {l: -Infinity, t: -Infinity, r: Infinity, b: Infinity};
        var auto = cs.contentVisibility === "auto", cutX = auto || cs.overflowX !== "visible", cutY = auto || cs.overflowY !== "visible";
        if (cutX || cutY) {
          // Overflow is cut at the padding box, inside the border.
          var pad = padding(el, cs, rect), inner = pad.boxes[0] || rect;
          if (pad.boxes.length > 1 || (!pad.sure && nsOf(el) !== SVG)) it.unproven = true;
          if (cutX) { cut.l = inner.l; cut.r = inner.r; }
          if (cutY) { cut.t = inner.t; cut.b = inner.b; }
          it.clip = meet(it.clip, cut);
          if (inner.rad) it.rounds = up.rounds.concat([inner]);
        }
      }
      // ::first-line restyles text that inherits from this block. Which words it
      // covers is not known here, so all of them must be readable in its color.
      var line = cs.display !== "inline" && cs.display !== "contents" ? getComputedStyle(el, "::first-line") : null;
      if (line && line.color) {
        var ink = line.webkitTextFillColor || line.color;
        if (ink !== (cs.webkitTextFillColor || cs.color)) it.inks = up.inks.concat([ink]);
        if (parseFloat(line.fontSize) < 4 || line.backgroundImage !== "none" || color(line.backgroundColor)[3] !== 0 ||
            line.textShadow !== cs.textShadow || line.webkitTextStrokeWidth !== cs.webkitTextStrokeWidth) it.unproven = true;
      }
      if (nsOf(el) === SVG) {
        // CSS backgrounds are not painted inside an SVG, but its shapes are.
        if (el.localName === "svg") it.layer = {under: up.layer, boxes: [{l: rect.l, t: rect.t, r: rect.r, b: rect.b, outer: rect}], color: [0, 0, 0, 0], alpha: 0, image: true, reach: 0};
      } else if (cs.display !== "contents") it.layer = layerOf(el, cs, rect, it.opacity, up.layer);
      infos.set(el, it);
    }
    return infos.get(e);
  }
  // grounds returns every color that may be painted under r, or null when that
  // is not known.
  function grounds(it, r) {
    var layers = [], out = base;
    for (var l = it.layer; l; l = l.under) {
      var full = !l.boxes;
      if (l.boxes) {
        var near = l.boxes.filter(function(p) {
          var o = p.outer, k = l.reach;
          return touch({l: o.l-k, t: o.t-k, r: o.r+k, b: o.b+k}, r);
        });
        if (!near.length) continue;
        full = near.some(function(p){ return within(p, r); });
        // Over a border or an outer shadow, whose color is not compared.
        if (!full && (l.border || l.reach)) return null;
      }
      if (l.image) return null;
      layers.push({color: l.color, alpha: l.alpha, sure: full && l.sure});
      if (full && l.sure && l.alpha > 0.99) break;
    }
    while (layers.length) {
      var top = layers.pop(), painted = out.map(function(c){ return over(top.color, top.alpha, c); });
      out = top.sure ? painted : out.concat(painted);
      if (out.length > 64) return null;
    }
    return out;
  }
  // contrastOK compares the text color with everything that may be under r,
  // the text's own shadow included.
  function contrastOK(it, r) {
    if (!it.rounds.every(function(p){ return within(p, meet(p, r)); })) return false;
    var under = grounds(it, r), shadow = it.cs.textShadow || "none";
    if (!under) return false;
    if (shadow !== "none") {
      var found = shadow.match(/[a-z]+\([^()]*\)/g);
      if (!found) return false;
      found.map(color).forEach(function(c){ under = under.concat(under.map(function(g){ return over(c, c[3], g); })); });
      if (under.length > 256) return false;
    }
    return [it.cs.webkitTextFillColor || it.cs.color].concat(it.inks).every(function(ink) {
      var fg = color(ink);
      return under.every(function(bg) {
        var a = luminance(over(fg, fg[3] * it.opacity, bg)), b = luminance(bg);
        return (Math.max(a, b)+0.05) / (Math.min(a, b)+0.05) >= 1.5;
      });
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
      (it.cs.webkitTextSecurity || "none") === "none" && !(parseFloat(it.cs.webkitTextStrokeWidth) > 0);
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
  api.label = function(e) {
    var it = info(e), cs = it.cs, r = box(rectOf(e)), px = parseFloat;
    // The text sits in the content box, unless it is indented out of it.
    r = {l: r.l+px(cs.borderLeftWidth)+px(cs.paddingLeft), t: r.t+px(cs.borderTopWidth)+px(cs.paddingTop),
      r: r.r-px(cs.borderRightWidth)-px(cs.paddingRight), b: r.b-px(cs.borderBottomWidth)-px(cs.paddingBottom)};
    return api.box(e) && styled(it) && px(cs.textIndent) === 0 && shown(it, r) === 2 && contrastOK(it, r);
  };
  api.text = function(n) {
    var value = String(n.nodeValue || "");
    if (!/\S/.test(value)) return value;
    var p = flatParent(n), it = p && info(p), out = "", all = true, any = false;
    // SVG text is painted with fill and stroke over shapes this does not read.
    if (it && styled(it) && nsOf(p) !== SVG) {
      var lines = rects(n, 0, value.length), glyphs = value.replace(/[\s\p{C}\p{M}]/gu, "").length, across = 0, tall = 0;
      var flat = /^horizontal/.test(it.cs.writingMode);
      lines.forEach(function(r){ var w = r.r-r.l, h = r.b-r.t; across += flat ? w : h; tall = Math.max(tall, flat ? h : w); });
      // Glyphs squeezed on top of each other are not readable.
      if (across < glyphs * tall / 6) lines = [];
      lines.forEach(function(r) {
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
