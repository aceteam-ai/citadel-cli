// Package cobrowsemask hides credential and one-time-code input values before
// a browser image can leave the node. It never reads those values.
package cobrowsemask

import "fmt"

// Script runs in each new document and in the current document. It keeps the
// control visible but makes its value invisible, including when a page changes
// the input type or inserts a field after the first capture.
const Script = `(() => {
  const selector = 'input[type="password" i], input[autocomplete~="one-time-code" i], textarea[autocomplete~="one-time-code" i]';
  const observed = new WeakSet();
  const mask = (root) => {
    for (const field of root.querySelectorAll(selector)) {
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
      if (element.shadowRoot) watch(element.shadowRoot);
    }
  };
  const watch = (root) => {
    if (observed.has(root)) return;
    observed.add(root);
    const observer = new MutationObserver(() => mask(root));
    observer.observe(root, {subtree: true, childList: true, attributes: true,
      attributeFilter: ['type', 'autocomplete', 'style']});
    mask(root);
  };
  watch(document);
})()`

// Command is the small CDP surface needed by both still and stream captures.
type Command func(method string, params map[string]any) (map[string]any, error)

// Install refuses capture unless Chrome acknowledges the script for future
// documents and evaluates it in the current document. Page.enable is required
// by Chrome for the page-domain script registration.
func Install(call Command) error {
	if _, err := call("Page.enable", nil); err != nil {
		return fmt.Errorf("capture mask unavailable: %w", err)
	}
	registration, err := call("Page.addScriptToEvaluateOnNewDocument", map[string]any{
		"source": Script, "worldName": "citadel-capture-mask", "runImmediately": true,
	})
	if err != nil {
		return fmt.Errorf("capture mask unavailable: %w", err)
	}
	if id, _ := registration["identifier"].(string); id == "" {
		return fmt.Errorf("capture mask unavailable")
	}
	result, err := call("Runtime.evaluate", map[string]any{"expression": Script, "returnByValue": true})
	if err != nil || result["exceptionDetails"] != nil || result["result"] == nil {
		return fmt.Errorf("capture mask unavailable")
	}
	return nil
}
