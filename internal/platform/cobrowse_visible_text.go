package platform

import (
	"context"
	"fmt"
	"time"
)

// visibleTextScript is inserted into isolated-world page reads. It reads a
// text node's value only after its rendered box, ancestors and contrast pass.
// Unknown backgrounds and clip paths fail closed instead of exposing hidden
// instructions to an agent.
const visibleTextScript = `
function visibleText(root, limit) {
  var out = "", dropped = 0, truncated = false;
  if (!root) return {text: out, dropped: dropped, truncated: truncated};
  var doc = document.documentElement;
  var docW = Math.max(doc.scrollWidth, window.innerWidth);
  var docH = Math.max(doc.scrollHeight, window.innerHeight);
  function color(s) {
    var m = /^rgba?\(\s*([\d.]+)[,\s]+([\d.]+)[,\s]+([\d.]+)(?:[,\s/]+([\d.]+))?\s*\)$/.exec(s);
    return m ? [Number(m[1]), Number(m[2]), Number(m[3]), m[4] === undefined ? 1 : Number(m[4])] : null;
  }
  function luminance(c) {
    var v = c.slice(0, 3).map(function(x) {
      x /= 255;
      return x <= 0.04045 ? x / 12.92 : Math.pow((x + 0.055) / 1.055, 2.4);
    });
    return 0.2126*v[0] + 0.7152*v[1] + 0.0722*v[2];
  }
  function perceivable(node) {
    var parent = node.parentElement;
    if (!parent) return false;
    var ancestors = [];
    for (var e = parent; e; e = e.parentElement) {
      var cs = getComputedStyle(e);
      if (cs.display === "none" || cs.visibility !== "visible" ||
          cs.contentVisibility === "hidden" || Number(cs.opacity) < 0.01 ||
          cs.clipPath !== "none") return false;
      if (e !== doc && cs.display !== "contents") {
        var er = e.getBoundingClientRect();
        if (er.width <= 0 || er.height <= 0) return false;
      }
      ancestors.push([e, cs]);
    }
    if (parseFloat(getComputedStyle(parent).fontSize) < 4) return false;
    var fg = color(getComputedStyle(parent).color);
    if (!fg || fg[3] < 0.01) return false;
    var bg = [255, 255, 255];
    for (var i = ancestors.length - 1; i >= 0; i--) {
      var style = ancestors[i][1];
      if (style.backgroundImage !== "none") return false;
      var layer = color(style.backgroundColor);
      if (!layer) return false;
      for (var j = 0; j < 3; j++) bg[j] = layer[j]*layer[3] + bg[j]*(1-layer[3]);
    }
    for (var k = 0; k < 3; k++) fg[k] = fg[k]*fg[3] + bg[k]*(1-fg[3]);
    var a = luminance(fg), b = luminance(bg);
    if ((Math.max(a, b)+0.05)/(Math.min(a, b)+0.05) < 1.5) return false;
    var range = document.createRange();
    range.selectNodeContents(node);
    var rects = range.getClientRects();
    for (var r = 0; r < rects.length; r++) {
      var box = rects[r];
      var left = box.left, top = box.top, right = box.right, bottom = box.bottom;
      if (right <= left || bottom <= top || right+window.scrollX <= 0 ||
          bottom+window.scrollY <= 0 || left+window.scrollX >= docW ||
          top+window.scrollY >= docH) continue;
      for (var n = 0; n < ancestors.length; n++) {
        var el = ancestors[n][0], cs2 = ancestors[n][1];
        var clipX = /(hidden|clip|scroll|auto)/.test(cs2.overflowX);
        var clipY = /(hidden|clip|scroll|auto)/.test(cs2.overflowY);
        if (!clipX && !clipY) continue;
        var ar = el.getBoundingClientRect();
        if (clipX) { left = Math.max(left, ar.left); right = Math.min(right, ar.right); }
        if (clipY) { top = Math.max(top, ar.top); bottom = Math.min(bottom, ar.bottom); }
      }
      if (right > left && bottom > top) return true;
    }
    return false;
  }
  var walk = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
  for (var node = walk.nextNode(); node; node = walk.nextNode()) {
    if (!perceivable(node)) { dropped++; continue; }
    var value = String(node.nodeValue || "");
    if (out && !/\s$/.test(out) && !/^\s/.test(value)) value = " " + value;
    if (value.length > limit-out.length) truncated = true;
    if (out.length < limit) out += value.slice(0, limit-out.length);
  }
  return {text: out, dropped: dropped, truncated: truncated};
}
`

// evaluateVisibleExtract reads the pinned main frame in an isolated world.
// The driver fence is checked after each awaited CDP step and before the
// value can leave this function.
func evaluateVisibleExtract(p pin, expr string) (any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := openCDPConn(ctx, p)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if err := p.check(); err != nil {
		return nil, err
	}
	tree, err := c.Call("Page.getFrameTree", nil)
	if err != nil {
		return nil, err
	}
	if err := p.check(); err != nil {
		return nil, err
	}
	frameID := rootFrameID(tree)
	if frameID == "" {
		return nil, ErrTargetChanged
	}
	world, err := c.Call("Page.createIsolatedWorld", map[string]any{"frameId": frameID, "worldName": "citadel-extract"})
	if err != nil {
		return nil, err
	}
	if err := p.check(); err != nil {
		return nil, err
	}
	contextID, ok := world["executionContextId"].(float64)
	if !ok || contextID <= 0 || contextID != float64(int(contextID)) {
		return nil, ErrTargetChanged
	}
	res, err := c.Call("Runtime.evaluate", map[string]any{
		"expression": expr, "contextId": int(contextID), "returnByValue": true,
	})
	if err != nil {
		return nil, err
	}
	if err := p.check(); err != nil {
		return nil, err
	}
	if res["exceptionDetails"] != nil {
		return nil, fmt.Errorf("extract script failed")
	}
	remote, _ := res["result"].(map[string]any)
	return remote["value"], nil
}
