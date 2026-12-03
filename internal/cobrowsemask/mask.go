// Package cobrowsemask hides form input values before a browser image can
// leave the node. It never reads those values.
package cobrowsemask

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
)

// Script runs in each new document and in the current document. It keeps the
// control visible but makes its value invisible, including ordinary code
// fields without autocomplete hints and type changes. Inaccessible closed
// roots are refused by the CDP capture guard; open roots can be rescanned.
const Script = `(() => {
  const selector = 'input, textarea, [contenteditable]';
  const nonTextTypes = new Set(['hidden', 'button', 'submit', 'reset', 'checkbox', 'radio', 'file', 'image', 'range', 'color']);
  const observed = new WeakSet();
  const mask = (root, observeRoots = true) => {
    for (const field of root.querySelectorAll(selector)) {
      if (field.localName === 'input' && nonTextTypes.has(field.type.toLowerCase())) continue;
      if (field.hasAttribute('contenteditable') && field.getAttribute('contenteditable') === 'false') continue;
      const style = field.style;
      for (const [name, value] of [
        ['-webkit-text-security', 'disc'],
        ['color', 'transparent'],
        ['-webkit-text-fill-color', 'transparent'],
        ['text-shadow', 'none'],
        ['caret-color', 'transparent']
      ]) {
        if (style.getPropertyValue(name) !== value || style.getPropertyPriority(name) !== 'important')
          style.setProperty(name, value, 'important');
      }
    }
    for (const element of root.querySelectorAll('*')) {
      if (element.shadowRoot) {
        if (observeRoots) watch(element.shadowRoot);
        else mask(element.shadowRoot, false);
      }
    }
  };
  const watch = (root) => {
    if (observed.has(root)) return;
    observed.add(root);
    const observer = new MutationObserver(() => mask(root));
    observer.observe(root, {subtree: true, childList: true, attributes: true,
      attributeFilter: ['type', 'autocomplete', 'style', 'contenteditable']});
    mask(root);
  };
  // This marker lives in the isolated world. It prevents duplicate observers,
  // while every capture still rescans the current document.
  if (window.__citadelCaptureMaskInstalled) {
    mask(document, false);
    return;
  }
  // This runs in an isolated world: page scripts cannot replace our DOM
  // methods or MutationObserver. New shadow roots are checked by CDP before
  // any screencast frame is published; inaccessible roots refuse capture.
  watch(document);
  Object.defineProperty(window, '__citadelCaptureMaskInstalled', {value: true});
})()`

// A page can set any predictable main-world property before attachment. Use a
// fresh name for each browser document and reuse it across CDP connections to
// the same document, so repeated still captures do not add observers.
type Guard struct{ script string }

type documentGuard struct {
	loaderID string
	script   string
}

var guardCache = struct {
	sync.Mutex
	byFrame map[string]documentGuard
	order   []string
}{byFrame: make(map[string]documentGuard)}

func guardForDocument(call Command) (*Guard, error) {
	res, err := call("Page.getFrameTree", nil)
	if err != nil {
		return nil, fmt.Errorf("capture mask unavailable: %w", err)
	}
	tree, _ := res["frameTree"].(map[string]any)
	frame, _ := tree["frame"].(map[string]any)
	frameID, _ := frame["id"].(string)
	loaderID, _ := frame["loaderId"].(string)
	if frameID == "" || loaderID == "" {
		return nil, fmt.Errorf("capture mask unavailable: document identity missing")
	}
	guardCache.Lock()
	defer guardCache.Unlock()
	if cached, ok := guardCache.byFrame[frameID]; ok && cached.loaderID == loaderID {
		return &Guard{script: cached.script}, nil
	}
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return nil, fmt.Errorf("capture mask unavailable: %w", err)
	}
	marker := "__citadelCaptureMaskInstalled_" + hex.EncodeToString(token[:])
	script := strings.ReplaceAll(Script, "__citadelCaptureMaskInstalled", marker)
	if _, exists := guardCache.byFrame[frameID]; !exists {
		guardCache.order = append(guardCache.order, frameID)
	}
	guardCache.byFrame[frameID] = documentGuard{loaderID: loaderID, script: script}
	if len(guardCache.order) > 1024 {
		delete(guardCache.byFrame, guardCache.order[0])
		guardCache.order = guardCache.order[1:]
	}
	return &Guard{script: script}, nil
}

// Command is the small CDP surface needed by both still and stream captures.
type Command func(method string, params map[string]any) (map[string]any, error)

// Install refuses capture unless Chrome acknowledges the script for future
// documents and evaluates it in the current document. Page.enable is required
// by Chrome for the page-domain script registration.
func Install(call Command) (*Guard, error) {
	if _, err := call("Page.enable", nil); err != nil {
		return nil, fmt.Errorf("capture mask unavailable: %w", err)
	}
	guard, err := guardForDocument(call)
	if err != nil {
		return nil, err
	}
	registration, err := call("Page.addScriptToEvaluateOnNewDocument", map[string]any{
		"source": guard.script, "runImmediately": true, "worldName": "citadel-capture-mask",
	})
	if err != nil {
		return nil, fmt.Errorf("capture mask unavailable: %w", err)
	}
	if id, _ := registration["identifier"].(string); id == "" {
		return nil, fmt.Errorf("capture mask unavailable")
	}
	if err := guard.Verify(call); err != nil {
		return nil, err
	}
	return guard, nil
}

// Verify checks the current document before each capture without registering
// another new-document script or document-wide observer on the CDP session.
func (guard *Guard) Verify(call Command) error {
	frameTree, err := call("Page.getFrameTree", nil)
	if err != nil {
		return fmt.Errorf("capture mask unavailable")
	}
	tree, _ := frameTree["frameTree"].(map[string]any)
	frame, _ := tree["frame"].(map[string]any)
	frameID, _ := frame["id"].(string)
	if frameID == "" {
		return fmt.Errorf("capture mask unavailable")
	}
	world, err := call("Page.createIsolatedWorld", map[string]any{"frameId": frameID, "worldName": "citadel-capture-mask"})
	if err != nil {
		return fmt.Errorf("capture mask unavailable")
	}
	contextID, ok := world["executionContextId"]
	if !ok {
		return fmt.Errorf("capture mask unavailable")
	}
	result, err := call("Runtime.evaluate", map[string]any{"expression": guard.script, "returnByValue": true, "contextId": contextID})
	if err != nil || result["exceptionDetails"] != nil || result["result"] == nil {
		return fmt.Errorf("capture mask unavailable")
	}
	return guard.Scan(call)
}

// Scan refuses embedded content that the isolated-world mask cannot inspect.
// Screencast callers run it after each frame is captured and before forwarding.
func (guard *Guard) Scan(call Command) error {
	// A closed root cannot be reached from the isolated world. CDP can see it
	// with pierce=true; refuse the capture rather than publishing an image
	// whose fields we cannot verify were masked.
	dom, err := call("DOM.getDocument", map[string]any{"depth": -1, "pierce": true})
	if err != nil || !captureTreeSafe(dom) {
		return fmt.Errorf("capture mask unavailable: unverified embedded content")
	}
	return nil
}

func captureTreeSafe(dom map[string]any) bool {
	root, ok := dom["root"].(map[string]any)
	if !ok {
		return false
	}
	stack := []map[string]any{root}
	for len(stack) > 0 {
		node := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if node["shadowRootType"] == "closed" {
			return false
		}
		if IsEmbeddedContent(node["nodeName"]) {
			return false
		}
		for _, field := range []string{"children", "shadowRoots", "pseudoElements"} {
			if children, ok := node[field].([]any); ok {
				for _, child := range children {
					if nested, ok := child.(map[string]any); ok {
						stack = append(stack, nested)
					}
				}
			}
		}
		for _, field := range []string{"contentDocument", "templateContent"} {
			if nested, ok := node[field].(map[string]any); ok {
				stack = append(stack, nested)
			}
		}
	}
	return true
}

// IsEmbeddedContent reports DOM nodes whose pixels can come from a document
// outside the isolated-world mask's reach.
func IsEmbeddedContent(name any) bool {
	switch name {
	case "IFRAME", "FRAME", "OBJECT", "EMBED", "FENCEDFRAME":
		return true
	default:
		return false
	}
}
