// Package cobrowsemask hides form input values before a browser image can
// leave the node. It never reads those values.
package cobrowsemask

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/aceteam-ai/citadel-cli/internal/cobrowsesensitive"
)

// Script runs in each new document and in the current document. It keeps the
// control visible but makes its value invisible for password and one-time-code
// fields, including code fields without autocomplete hints and type changes.
// Closed roots present before the first installation are refused by the CDP
// capture guard; open roots can be rescanned.
const Script = `(() => {
  const installed = window.__citadelCaptureMaskInstalled;
  if (installed) {
    if (typeof installed.remask !== 'function') throw new Error('capture mask state unavailable');
    installed.remask();
    return;
  }
  const selector = 'input';
  const nonTextTypes = new Set(['hidden', 'button', 'submit', 'reset', 'checkbox', 'radio', 'file', 'image', 'range', 'color']);
` + cobrowsesensitive.AutocompleteScript + `
  const sensitive = field => {
    if (field.type === 'password' || sensitiveAC(field.autocomplete)) return true;
    if (nonTextTypes.has(field.type)) return false;
    const label = String(field.name || '') + ' ' + String(field.id || '');
    if (/(?:^|[^a-z])(otp|one.?time|verification.?code|auth.?code|pin|code)(?:$|[^a-z])/i.test(label)) return true;
    const max = Number(field.maxLength);
    return field.inputMode === 'numeric' && max > 0 && max <= 8;
  };
  const observed = new WeakSet();
  let observedCount = 0;
  const mask = (root, observeRoots = true) => {
    for (const field of root.querySelectorAll(selector)) {
      if (!sensitive(field)) continue;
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
    observedCount++;
    const observer = new MutationObserver(() => mask(root));
    observer.observe(root, {subtree: true, childList: true, attributes: true,
      attributeFilter: ['type', 'autocomplete', 'name', 'id', 'inputmode', 'maxlength', 'style']});
    mask(root);
  };
  // This state lives in the isolated world. Repeated captures call the same
  // remask closure, whose WeakSet also covers roots found after installation.
  // This runs in an isolated world: page scripts cannot replace our DOM
  // methods or MutationObserver. New open roots are checked by CDP before
  // any screencast frame is published.
  watch(document);
  Object.defineProperty(window, '__citadelCaptureMaskInstalled', {
    value: Object.freeze({remask: () => mask(document), observedCount: () => observedCount})
  });
})()`

// ErrMaskNeedsRefresh tells a stream to mask a newly joined same-origin frame
// and capture a new image before publishing it.
var ErrMaskNeedsRefresh = errors.New("capture mask refresh required")

// A page can set any predictable main-world property before attachment. Use a
// fresh name for each browser document and reuse it across CDP connections to
// the same document, so repeated still captures do not add observers.
type Guard struct {
	script         string
	frameID        string
	loaderID       string
	mu             sync.Mutex
	verifiedFrames map[string]string // frame ID to loader ID
	scanReady      bool
}

type documentGuard struct {
	loaderID string
	script   string
	ready    bool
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
		return &Guard{script: cached.script, frameID: frameID, loaderID: loaderID, scanReady: cached.ready}, nil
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
	return &Guard{script: script, frameID: frameID, loaderID: loaderID}, nil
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
	guardCache.Lock()
	if cached, ok := guardCache.byFrame[guard.frameID]; ok && cached.loaderID == guard.loaderID && cached.script == guard.script {
		cached.ready = true
		guardCache.byFrame[guard.frameID] = cached
	}
	guardCache.Unlock()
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
	verified := make(map[string]string)
	if err := guard.verifyFrameTree(call, tree, "", verified); err != nil {
		return fmt.Errorf("capture mask unavailable")
	}
	guard.mu.Lock()
	guard.verifiedFrames = verified
	guard.mu.Unlock()
	return guard.Scan(call)
}

func (guard *Guard) verifyFrameTree(call Command, tree map[string]any, parentOrigin string, verified map[string]string) error {
	frame, _ := tree["frame"].(map[string]any)
	frameID, _ := frame["id"].(string)
	loaderID, _ := frame["loaderId"].(string)
	origin, _ := frame["securityOrigin"].(string)
	if parentOrigin != "" && origin != parentOrigin {
		return nil // cross-origin pixels remain visible until frame masking supports them
	}
	if frameID == "" || loaderID == "" {
		return fmt.Errorf("document identity missing")
	}
	world, err := call("Page.createIsolatedWorld", map[string]any{"frameId": frameID, "worldName": "citadel-capture-mask"})
	if err != nil {
		return err
	}
	contextID, ok := world["executionContextId"]
	if !ok {
		return fmt.Errorf("isolated world unavailable")
	}
	result, err := call("Runtime.evaluate", map[string]any{"expression": guard.script, "returnByValue": true, "contextId": contextID})
	if err != nil || result["exceptionDetails"] != nil || result["result"] == nil {
		return fmt.Errorf("mask evaluation failed")
	}
	verified[frameID] = loaderID
	if children, ok := tree["childFrames"].([]any); ok {
		for _, child := range children {
			nested, ok := child.(map[string]any)
			if !ok || guard.verifyFrameTree(call, nested, origin, verified) != nil {
				return fmt.Errorf("child frame mask failed")
			}
		}
	}
	return nil
}

// Scan checks the same-origin frames and unsupported embedded content.
// Screencast callers run it after each frame is captured and before forwarding.
func (guard *Guard) Scan(call Command) error {
	frameTree, err := call("Page.getFrameTree", nil)
	if err != nil {
		return fmt.Errorf("capture mask unavailable: frame tree unavailable")
	}
	tree, _ := frameTree["frameTree"].(map[string]any)
	current := make(map[string]string)
	if !collectFrameTree(tree, "", current) {
		return fmt.Errorf("capture mask unavailable: frame identity missing")
	}
	guard.mu.Lock()
	verified := guard.verifiedFrames
	allowLateClosed := guard.scanReady
	guard.mu.Unlock()
	for id, loader := range current {
		if verified[id] != loader {
			return ErrMaskNeedsRefresh
		}
	}
	// A closed root present at initial installation cannot be reached from the
	// isolated world. Later closed roots are a documented visibility limit.
	dom, err := call("DOM.getDocument", map[string]any{"depth": -1, "pierce": true})
	if err != nil || !captureTreeSafe(dom, current, allowLateClosed) {
		return fmt.Errorf("capture mask unavailable: unverified embedded content")
	}
	guard.mu.Lock()
	guard.scanReady = true
	guard.mu.Unlock()
	return nil
}

func collectFrameTree(tree map[string]any, parentOrigin string, frames map[string]string) bool {
	frame, _ := tree["frame"].(map[string]any)
	id, _ := frame["id"].(string)
	loader, _ := frame["loaderId"].(string)
	origin, _ := frame["securityOrigin"].(string)
	if parentOrigin != "" && origin != parentOrigin {
		return true
	}
	if id == "" || loader == "" {
		return false
	}
	frames[id] = loader
	if children, ok := tree["childFrames"].([]any); ok {
		for _, child := range children {
			nested, ok := child.(map[string]any)
			if !ok || !collectFrameTree(nested, origin, frames) {
				return false
			}
		}
	}
	return true
}

func captureTreeSafe(dom map[string]any, verified map[string]string, allowLateClosed bool) bool {
	root, ok := dom["root"].(map[string]any)
	if !ok {
		return false
	}
	stack := []map[string]any{root}
	for len(stack) > 0 {
		node := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if node["shadowRootType"] == "closed" && !allowLateClosed {
			return false
		}
		if node["nodeName"] == "IFRAME" || node["nodeName"] == "FRAME" || node["nodeName"] == "FENCEDFRAME" {
			frameID, _ := node["frameId"].(string)
			if verified[frameID] == "" {
				continue // cross-origin frame; do not inspect or change its contents
			}
		} else if IsEmbeddedContent(node["nodeName"]) {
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
