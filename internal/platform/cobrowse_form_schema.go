package platform

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// FormField describes a control without disclosing its current value.
type FormField struct {
	Label     string `json:"label"`
	Kind      string `json:"kind"`
	Frame     string `json:"frame,omitempty"`
	Required  bool   `json:"required"`
	Ambiguous bool   `json:"ambiguous"`
}

type FormSchemaResult struct {
	Fields    []FormField `json:"fields"`
	Truncated bool        `json:"truncated"`
}

// formSchemaExpression has no caller-controlled script or selector. It visits
// only same-origin documents and open shadow roots. Values are never read.
const formSchemaExpression = `(function(){
  const fields = [], maxFields = 100, maxNodes = 3000;
  let nodes = 0, truncated = false, exhausted = false;
  const clip = (s, n) => String(s || '').trim().slice(0, n);
  function labelText(node) {
    const parts = [];
    function visit(current) {
      if (current.nodeType === Node.TEXT_NODE) {
        parts.push(current.nodeValue || '');
        return;
      }
      if (current.nodeType !== Node.ELEMENT_NODE && current.nodeType !== Node.DOCUMENT_FRAGMENT_NODE) return;
      if (current.nodeType === Node.ELEMENT_NODE) {
        const tag = current.tagName.toLowerCase();
        if (tag === 'input' || tag === 'textarea' || tag === 'select' ||
            tag === 'script' || tag === 'style' || current.isContentEditable ||
            current.hasAttribute('contenteditable')) return;
      }
      for (const child of current.childNodes) visit(child);
    }
    visit(node);
    return clip(parts.join(' '), 160);
  }
  function nameOf(el) {
    const direct = clip(el.getAttribute('aria-label'), 160);
    if (direct) return direct;
    const refs = clip(el.getAttribute('aria-labelledby'), 400).split(/\s+/).filter(Boolean);
    if (refs.length) {
      const root = el.getRootNode();
      const text = refs.map(id => root.getElementById && root.getElementById(id))
        .filter(Boolean).map(labelText).join(' ');
      if (clip(text, 160)) return clip(text, 160);
    }
    if (el.labels && el.labels.length) {
      const text = Array.from(el.labels).map(labelText).join(' ');
      if (clip(text, 160)) return clip(text, 160);
    }
    return clip(el.getAttribute('title'), 160);
  }
  function walk(root, frame, depth) {
    if (depth > 8) { truncated = true; return; }
    if (exhausted) return;
    for (const el of Array.from(root.children || [])) {
      if (++nodes > maxNodes) { truncated = exhausted = true; return; }
      const tag = el.tagName.toLowerCase();
      if (tag === 'input' || tag === 'textarea' || tag === 'select') {
        const kind = tag === 'input' ? clip(el.type, 32).toLowerCase() : tag;
        if (kind !== 'hidden') {
          if (fields.length === maxFields) { truncated = exhausted = true; return; }
          fields.push({label: nameOf(el), kind, frame, required: !!el.required});
        }
      }
      if (el.shadowRoot) walk(el.shadowRoot, frame, depth + 1);
      if (tag === 'iframe') {
        try {
          const child = el.contentDocument;
          if (child && el.contentWindow.location.origin === location.origin)
            walk(child, frame ? frame + '.' + nodes : String(nodes), depth + 1);
        } catch (_) { /* Cross-origin frames are never inspected. */ }
      }
      walk(el, frame, depth);
      if (exhausted) return;
    }
  }
  walk(document, '', 0);
  return {fields, truncated};
})()`

// FormSchema reads the pinned page, refusing a human handoff or page change.
func (m *CobrowseSessionManager) FormSchema(id string) (FormSchemaResult, error) {
	s, err := m.sessionForAction(id)
	if err != nil {
		return FormSchemaResult{}, err
	}
	budget, cancel := newActionBudget()
	defer cancel()
	p, err := s.pinActionCtx(budget.op)
	if err != nil {
		return FormSchemaResult{}, err
	}
	conn, err := openCDPConn(budget.act, p)
	if err != nil {
		return FormSchemaResult{}, err
	}
	defer conn.Close()
	if err := s.fence(budget.op, p); err != nil {
		return FormSchemaResult{}, err
	}
	tree, err := conn.Call("Page.getFrameTree", nil)
	if err != nil {
		return FormSchemaResult{}, err
	}
	frameID := rootFrameID(tree)
	if frameID == "" {
		return FormSchemaResult{}, ErrTargetChanged
	}
	if err := s.fence(budget.op, p); err != nil {
		return FormSchemaResult{}, err
	}
	world, err := conn.Call("Page.createIsolatedWorld", map[string]any{"frameId": frameID, "worldName": "citadel-form-schema"})
	if err != nil {
		return FormSchemaResult{}, err
	}
	contextID, ok := world["executionContextId"].(float64)
	if !ok || contextID <= 0 || contextID != float64(int(contextID)) {
		return FormSchemaResult{}, ErrTargetChanged
	}
	if err := s.fence(budget.op, p); err != nil {
		return FormSchemaResult{}, err
	}
	res, err := conn.Call("Runtime.evaluate", map[string]any{"expression": formSchemaExpression, "contextId": int(contextID), "returnByValue": true, "awaitPromise": false})
	if err != nil {
		return FormSchemaResult{}, err
	}
	if err := s.fence(budget.op, p); err != nil {
		return FormSchemaResult{}, err
	}
	if res["exceptionDetails"] != nil {
		return FormSchemaResult{}, fmt.Errorf("form schema could not be read")
	}
	remote, ok := res["result"].(map[string]any)
	if !ok {
		return FormSchemaResult{}, fmt.Errorf("form schema could not be read")
	}
	value := remote["value"]
	return decodeFormSchema(value)
}

func decodeFormSchema(value any) (FormSchemaResult, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return FormSchemaResult{}, err
	}
	var result FormSchemaResult
	if err := json.Unmarshal(encoded, &result); err != nil || result.Fields == nil {
		return FormSchemaResult{}, fmt.Errorf("invalid form schema result")
	}
	if len(result.Fields) > 100 {
		result.Fields, result.Truncated = result.Fields[:100], true
	}
	seen := make(map[string]int, len(result.Fields))
	for i := range result.Fields {
		field := &result.Fields[i]
		field.Label = clipFormText(field.Label, 160)
		field.Kind = clipFormText(field.Kind, 32)
		field.Frame = clipFormText(field.Frame, 64)
		if field.Label != "" {
			seen[strings.ToLower(field.Label)]++
		}
	}
	for i := range result.Fields {
		field := &result.Fields[i]
		field.Ambiguous = field.Label == "" || seen[strings.ToLower(field.Label)] > 1
	}
	return result, nil
}

func clipFormText(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) > max {
		end := max
		for end > 0 && !utf8.RuneStart(s[end]) {
			end--
		}
		return s[:end]
	}
	return s
}
