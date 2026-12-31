package platform

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// stripInvisibleText removes characters that cannot be seen in extracted text.
// Line breaks and tabs remain available to callers that preserve whitespace.
func stripInvisibleText(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return r
		}
		if unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Variation_Selector, r) {
			return -1
		}
		return r
	}, s)
}

// visibleTextScript uses the same rendered-text checks as Snapshot for page
// signals and extract. Keeping one visibility policy prevents the reads from
// disagreeing about CSS effects or modern color spaces.
const visibleTextScript = perceivableTextScript + `
function visibleText(root, limit) {
  var out = "", dropped = 0, truncated = false;
  if (!root) return {text: out, dropped: dropped, truncated: truncated};
  var walk = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
  for (var node = walk.nextNode(); node; node = walk.nextNode()) {
    var value = perceivable.text(node);
    value = value.replace(/[\p{Cc}\p{Cf}\p{Variation_Selector}]/gu,
      function(ch) { return ch === "\n" || ch === "\r" || ch === "\t" ? ch : ""; });
    if (!value) continue;
    if (out && !/\s$/.test(out) && !/^\s/.test(value)) value = " " + value;
    if (value.length > limit-out.length) truncated = true;
    if (out.length < limit) out += value.slice(0, limit-out.length);
  }
  return {text: out, dropped: perceivable.dropped, truncated: truncated};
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
