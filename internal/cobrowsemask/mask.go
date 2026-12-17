// Package cobrowsemask hides form input values before a browser image can
// leave the node. It never reads those values.
package cobrowsemask

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/aceteam-ai/citadel-cli/internal/cobrowsesensitive"
)

// Script runs in each new document and in the current document. It keeps the
// control visible but makes its value invisible for password and one-time-code
// fields, including OTP names without autocomplete hints and type changes.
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
` + cobrowsesensitive.AutocompleteScript + `
  const sensitive = field => sensitiveField(field.type, field.autocomplete, field.name, field.id);
  let observed = new WeakSet();
  let observers = [];
  let observedCount = 0;
  const maskField = field => {
      if (!sensitive(field)) return;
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
  };
  const mask = (root, observeRoots = true) => {
    if (root.nodeType === 1 && root.matches(selector)) maskField(root);
    for (const field of root.querySelectorAll(selector)) maskField(field);
    if (root.shadowRoot) {
      if (observeRoots) watch(root.shadowRoot);
      else mask(root.shadowRoot, false);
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
    // A still capture can use another isolated world. Keep each observer's
    // mutation work proportional to the changed nodes, not the whole page.
    const observer = new MutationObserver(records => {
      for (const record of records) {
        if (record.type === 'attributes') {
          if (record.target.matches(selector)) maskField(record.target);
          continue;
        }
        for (const added of record.addedNodes) {
          if (added.nodeType === 1 || added.nodeType === 11) mask(added);
        }
      }
    });
    observers.push(observer);
    observer.observe(root, {subtree: true, childList: true, attributes: true,
      attributeFilter: ['type', 'autocomplete', 'name', 'id', 'style']});
    mask(root);
  };
  // This state lives in the isolated world. Repeated captures call the same
  // remask closure, whose WeakSet also covers roots found after installation.
  // This runs in an isolated world: page scripts cannot replace our DOM
  // methods or MutationObserver. New open roots are checked by CDP before
  // any screencast frame is published.
  watch(document);
  Object.defineProperty(window, '__citadelCaptureMaskInstalled', {
    value: Object.freeze({
      remask: () => { watch(document); mask(document); },
      stop: () => {
        for (const observer of observers) observer.disconnect();
        observers = [];
        observed = new WeakSet();
        observedCount = 0;
      },
      observedCount: () => observedCount
    })
  });
})()`

// ErrMaskNeedsRefresh tells a stream to mask a newly joined same-origin frame
// and capture a new image before publishing it.
var ErrMaskNeedsRefresh = errors.New("capture mask refresh required")

// A page can set any predictable main-world property before attachment. Use a
// fresh name for each browser document and reuse it across CDP connections to
// the same document. A new DevTools session may still create another isolated
// world; the observer above limits its work to changed nodes.
type Guard struct {
	script            string
	marker            string
	worldName         string
	registrationID    string
	frameID           string
	loaderID          string
	mu                sync.Mutex
	verifiedFrames    map[string]string // frame ID to loader ID
	contexts          map[string]any    // frame ID to this CDP session's isolated context
	verifiedOpenRoots map[int]struct{}  // DOM node IDs seen after a mask pass
	scanReady         bool
}

// WorldName identifies this guard's isolated browser world for diagnostics.
func (guard *Guard) WorldName() string { return guard.worldName }

type documentGuard struct {
	loaderID string
	script   string
	marker   string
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
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return nil, fmt.Errorf("capture mask unavailable: %w", err)
	}
	worldName := "citadel-capture-mask-" + hex.EncodeToString(token[:])
	guardCache.Lock()
	defer guardCache.Unlock()
	if cached, ok := guardCache.byFrame[frameID]; ok && cached.loaderID == loaderID {
		return &Guard{script: cached.script, marker: cached.marker, worldName: worldName, frameID: frameID, loaderID: loaderID, scanReady: cached.ready}, nil
	}
	marker := "__citadelCaptureMaskInstalled_" + hex.EncodeToString(token[:])
	script := strings.ReplaceAll(Script, "__citadelCaptureMaskInstalled", marker)
	if _, exists := guardCache.byFrame[frameID]; !exists {
		guardCache.order = append(guardCache.order, frameID)
	}
	guardCache.byFrame[frameID] = documentGuard{loaderID: loaderID, script: script, marker: marker}
	if len(guardCache.order) > 1024 {
		delete(guardCache.byFrame, guardCache.order[0])
		guardCache.order = guardCache.order[1:]
	}
	return &Guard{script: script, marker: marker, worldName: worldName, frameID: frameID, loaderID: loaderID}, nil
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
		"source": guard.script, "runImmediately": true, "worldName": guard.worldName,
	})
	if err != nil {
		return nil, fmt.Errorf("capture mask unavailable: %w", err)
	}
	id, _ := registration["identifier"].(string)
	if id == "" {
		return nil, fmt.Errorf("capture mask unavailable")
	}
	guard.registrationID = id
	if err := guard.Verify(call); err != nil {
		guard.Stop(call)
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
// another new-document script on the same CDP session.
func (guard *Guard) Verify(call Command) error {
	frameTree, err := call("Page.getFrameTree", nil)
	if err != nil {
		return fmt.Errorf("capture mask unavailable")
	}
	tree, _ := frameTree["frameTree"].(map[string]any)
	verified := make(map[string]string)
	contexts := make(map[string]any)
	err = guard.verifyFrameTree(call, tree, "", verified, contexts)
	guard.mu.Lock()
	guard.contexts = contexts
	guard.mu.Unlock()
	if err != nil {
		return fmt.Errorf("capture mask unavailable")
	}
	guard.mu.Lock()
	guard.verifiedFrames = verified
	guard.mu.Unlock()
	return guard.scan(call, true)
}

func (guard *Guard) verifyFrameTree(call Command, tree map[string]any, parentOrigin string, verified map[string]string, contexts map[string]any) error {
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
	world, err := call("Page.createIsolatedWorld", map[string]any{"frameId": frameID, "worldName": guard.worldName})
	if err != nil {
		return err
	}
	contextID, ok := world["executionContextId"]
	if !ok {
		return fmt.Errorf("isolated world unavailable")
	}
	contexts[frameID] = contextID
	result, err := call("Runtime.evaluate", map[string]any{"expression": guard.script, "returnByValue": true, "contextId": contextID})
	if err != nil || result["exceptionDetails"] != nil || result["result"] == nil {
		return fmt.Errorf("mask evaluation failed")
	}
	verified[frameID] = loaderID
	if children, ok := tree["childFrames"].([]any); ok {
		for _, child := range children {
			nested, ok := child.(map[string]any)
			if !ok || guard.verifyFrameTree(call, nested, origin, verified, contexts) != nil {
				return fmt.Errorf("child frame mask failed")
			}
		}
	}
	return nil
}

// Stop disconnects this CDP session's observers. Each connection has its own
// isolated world, so closing one never disables a concurrent capture.
func (guard *Guard) Stop(call Command) {
	guard.mu.Lock()
	contexts := guard.contexts
	guard.contexts = nil
	registrationID := guard.registrationID
	guard.registrationID = ""
	guard.mu.Unlock()
	if registrationID != "" {
		_, _ = call("Page.removeScriptToEvaluateOnNewDocument", map[string]any{"identifier": registrationID})
	}
	for _, id := range contexts {
		_, _ = call("Runtime.evaluate", map[string]any{
			"contextId": id, "expression": "window[" + strconv.Quote(guard.marker) + "]?.stop?.()",
		})
	}
}

// Scan checks the same-origin frames and reachable shadow roots.
// Screencast callers run it after each frame is captured and before forwarding.
func (guard *Guard) Scan(call Command) error {
	return guard.scan(call, false)
}

func (guard *Guard) scan(call Command, afterMaskPass bool) error {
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
	if err != nil {
		return fmt.Errorf("capture mask unavailable: DOM scan failed")
	}
	openRoots := make(map[int]struct{})
	if !captureTreeSafe(dom, current, allowLateClosed, openRoots) {
		return fmt.Errorf("capture mask unavailable: inaccessible document content")
	}
	guard.mu.Lock()
	if !afterMaskPass {
		for id := range openRoots {
			if _, seen := guard.verifiedOpenRoots[id]; !seen {
				guard.mu.Unlock()
				return ErrMaskNeedsRefresh
			}
		}
	}
	guard.verifiedOpenRoots = openRoots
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

func captureTreeSafe(dom map[string]any, verified map[string]string, allowLateClosed bool, openRoots map[int]struct{}) bool {
	root, ok := dom["root"].(map[string]any)
	if !ok {
		return false
	}
	stack := []map[string]any{root}
	for len(stack) > 0 {
		node := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if isPDFPlugin(node) {
			// Chrome's PDF viewer exposes an EMBED/OBJECT with an internal
			// document or closed user-agent root. It cannot be inspected as
			// ordinary page DOM; keep the tab usable under the documented
			// unmasked-plugin limit.
			continue
		}
		if node["shadowRootType"] == "closed" && !allowLateClosed {
			return false
		}
		if node["shadowRootType"] == "open" {
			if id, ok := node["nodeId"].(float64); ok && id > 0 {
				openRoots[int(id)] = struct{}{}
			} else if id, ok := node["nodeId"].(int); ok && id > 0 {
				openRoots[id] = struct{}{}
			}
		}
		if IsEmbeddedContent(node["nodeName"]) {
			frameID, _ := node["frameId"].(string)
			if verified[frameID] == "" {
				// A PDF plugin or a cross-origin embedded document has no
				// reachable mask world. Keep its live page and viewer usable;
				// its pixels are an explicit capture limit.
				continue
			}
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

func isPDFPlugin(node map[string]any) bool {
	if node["nodeName"] != "EMBED" && node["nodeName"] != "OBJECT" {
		return false
	}
	attrs, _ := node["attributes"].([]any)
	for i := 0; i+1 < len(attrs); i += 2 {
		name, _ := attrs[i].(string)
		value, _ := attrs[i+1].(string)
		if strings.EqualFold(name, "type") && strings.EqualFold(value, "application/pdf") {
			return true
		}
	}
	return false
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
