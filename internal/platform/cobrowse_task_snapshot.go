package platform

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/cobrowsesensitive"
	"github.com/aceteam-ai/citadel-cli/internal/cobrowsetask"
)

const taskSensitiveScript = cobrowsesensitive.AutocompleteScript + `
	if (location.protocol !== "http:" && location.protocol !== "https:") return null;
	function visible(e) {
		var r = e.getBoundingClientRect(), s = getComputedStyle(e);
		return r.width > 0 && r.height > 0 && s.visibility !== "hidden" && s.display !== "none";
	}
	var controls = document.querySelectorAll("input,textarea,select");
	if (controls.length > 512) return null;
	for (var j = 0; j < controls.length; j++) {
		var e = controls[j], type = String(e.type || e.tagName || "").toLowerCase();
		if (visible(e) && sensitiveField(type, e.getAttribute("autocomplete"), e.name, e.id)) return {sensitive: true};
	}
`

const taskSnapshotScript = `(function(){` + taskSensitiveScript + `
	var links = [], fields = [];
	var anchors = document.querySelectorAll("a[href]");
	for (var i = 0; i < anchors.length && i < 512 && links.length < 128; i++) {
		var a = anchors[i];
		if (!visible(a) || a.querySelector("input,textarea,[contenteditable]")) continue;
		links.push({text: String(a.innerText || "").slice(0, 160), href: String(a.href || "").slice(0, 2048), chrome: !!a.closest("nav,header,[role=navigation]")});
	}
	for (var j = 0; j < controls.length; j++) {
		var e = controls[j], type = String(e.type || e.tagName || "").toLowerCase();
		if (!visible(e)) continue;
		if (fields.length >= 64) continue;
		var label = e.getAttribute("aria-label") || (e.labels && e.labels[0] && e.labels[0].innerText) || "";
		fields.push({label: String(label).slice(0, 160), type: type.slice(0, 32)});
	}
	return {url: location.href, title: document.title, text: String(document.body ? document.body.innerText : "").slice(0, 32768), links: links, fields: fields};
})()`

func taskExtractScript(selector string) string {
	quoted, _ := json.Marshal(selector)
	return `(function(){` + taskSensitiveScript + `
		var e;
		try { e = document.querySelector(` + string(quoted) + `); } catch (_) { return null; }
		if (!e || !visible(e) || e.closest("script,style,template,noscript,input,textarea,select")) return null;
		return {url: location.href, text: String(e.innerText || "").slice(0, 2048)};
	})()`
}

// TaskSnapshot reads only the active page, under the ordinary page and driver
// fences. A visible password control yields a human handoff instead of content.
func (m *CobrowseSessionManager) TaskSnapshot(ctx context.Context, id string) (cobrowsetask.Snapshot, error) {
	s, err := m.sessionForAction(id)
	if err != nil {
		return cobrowsetask.Snapshot{}, err
	}
	if !taskSessionDownloadDenied(s) {
		return cobrowsetask.Snapshot{}, cobrowsetask.ErrNeedsHuman
	}
	p, err := s.pinActionCtx(ctx)
	if err != nil {
		return cobrowsetask.Snapshot{}, err
	}
	if err := pageActiveErr(ctx, p); err != nil {
		return cobrowsetask.Snapshot{}, err
	}
	c, closeFn, err := pageSignalsConnect(ctx, p)
	if err != nil {
		return cobrowsetask.Snapshot{}, err
	}
	defer closeFn()
	return readTaskSnapshotOn(c, func() error { return s.fence(ctx, p) })
}

func readTaskSnapshotOn(c cdpCaller, fence func() error) (cobrowsetask.Snapshot, error) {
	obj, rawURL, err := readTaskPageOn(c, fence, taskSnapshotScript)
	if err != nil {
		return cobrowsetask.Snapshot{}, err
	}
	snapshot := cobrowsetask.Snapshot{}
	snapshot.URL, _ = obj["url"].(string)
	if snapshot.URL != rawURL {
		return cobrowsetask.Snapshot{}, ErrTargetChanged
	}
	snapshot.Title, _ = obj["title"].(string)
	snapshot.Text, _ = obj["text"].(string)
	for _, item := range toTaskObjects(obj["links"], 128) {
		link := cobrowsetask.Link{}
		link.Text, _ = item["text"].(string)
		link.Href, _ = item["href"].(string)
		link.Chrome, _ = item["chrome"].(bool)
		snapshot.Links = append(snapshot.Links, link)
	}
	for _, item := range toTaskObjects(obj["fields"], 64) {
		field := cobrowsetask.Field{}
		field.Label, _ = item["label"].(string)
		field.Type, _ = item["type"].(string)
		snapshot.Fields = append(snapshot.Fields, field)
	}
	return cobrowsetask.CompactSnapshot(snapshot), nil
}

// TaskExtract repeats the sensitive-page check after the model reply and reads
// rendered text in an isolated world. Page scripts cannot replace the JS APIs.
func (m *CobrowseSessionManager) TaskExtract(ctx context.Context, id, selector string) (string, error) {
	if len(selector) == 0 || len(selector) > 256 || strings.TrimSpace(selector) == "" {
		return "", errors.New("task selector is unavailable")
	}
	s, err := m.sessionForAction(id)
	if err != nil {
		return "", err
	}
	if !taskSessionDownloadDenied(s) {
		return "", cobrowsetask.ErrNeedsHuman
	}
	p, err := s.pinActionCtx(ctx)
	if err != nil {
		return "", err
	}
	if err := pageActiveErr(ctx, p); err != nil {
		return "", err
	}
	c, closeFn, err := pageSignalsConnect(ctx, p)
	if err != nil {
		return "", err
	}
	defer closeFn()
	obj, rawURL, err := readTaskPageOn(c, func() error { return s.fence(ctx, p) }, taskExtractScript(selector))
	if err != nil {
		return "", err
	}
	if url, _ := obj["url"].(string); url != rawURL {
		return "", ErrTargetChanged
	}
	value, ok := obj["text"].(string)
	if !ok {
		return "", errors.New("task selector is unavailable")
	}
	return value, nil
}

func taskSessionDownloadDenied(s *cobrowseSession) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.downloadDeny
}

func readTaskPageOn(c cdpCaller, fence func() error, script string) (map[string]any, string, error) {
	refuse := errors.New("task page snapshot is unavailable")
	tree, err := c.Call("Page.getFrameTree", nil)
	if err != nil {
		return nil, "", refuse
	}
	if err := fence(); err != nil {
		return nil, "", err
	}
	frameID := rootFrameID(tree)
	ft, _ := tree["frameTree"].(map[string]any)
	frame, _ := ft["frame"].(map[string]any)
	rawURL, _ := frame["url"].(string)
	u, parseErr := url.Parse(rawURL)
	if frameID == "" || parseErr != nil || u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, "", refuse
	}
	if children, _ := ft["childFrames"].([]any); len(children) != 0 {
		return nil, "", cobrowsetask.ErrNeedsHuman
	}
	dom, err := c.Call("DOM.getDocument", map[string]any{"depth": -1, "pierce": true})
	if err != nil {
		return nil, "", refuse
	}
	root, _ := dom["root"].(map[string]any)
	if root == nil {
		return nil, "", refuse
	}
	if taskDOMNeedsHuman(root) {
		return nil, "", cobrowsetask.ErrNeedsHuman
	}
	if err := fence(); err != nil {
		return nil, "", err
	}
	w, err := c.Call("Page.createIsolatedWorld", map[string]any{"frameId": frameID, "worldName": "citadel-task-snapshot"})
	if err != nil {
		return nil, "", refuse
	}
	if err := fence(); err != nil {
		return nil, "", err
	}
	ctxID, ok := w["executionContextId"].(float64)
	if !ok || ctxID == 0 {
		return nil, "", refuse
	}
	res, err := c.Call("Runtime.evaluate", map[string]any{"expression": script, "contextId": int(ctxID), "returnByValue": true})
	if err != nil || res["exceptionDetails"] != nil {
		return nil, "", refuse
	}
	if err := fence(); err != nil {
		return nil, "", err
	}
	remote, _ := res["result"].(map[string]any)
	obj, _ := remote["value"].(map[string]any)
	if obj == nil {
		return nil, "", refuse
	}
	if sensitive, _ := obj["sensitive"].(bool); sensitive {
		return nil, "", cobrowsetask.ErrNeedsHuman
	}
	return obj, rawURL, nil
}

// The task deliberately refuses embedded frames and any author shadow tree.
// A closed shadow root is visible to CDP but not to page JavaScript.
func taskDOMNeedsHuman(root map[string]any) bool {
	var walk func(map[string]any, int) bool
	walk = func(node map[string]any, depth int) bool {
		if depth > 10_000 || node == nil {
			return true
		}
		name, _ := node["nodeName"].(string)
		if name == "IFRAME" || name == "FRAME" {
			return true
		}
		for _, key := range []string{"shadowRoots", "children", "pseudoElements"} {
			items, _ := node[key].([]any)
			for _, item := range items {
				child, _ := item.(map[string]any)
				if key == "shadowRoots" {
					kind, _ := child["shadowRootType"].(string)
					if kind != "user-agent" {
						return true
					}
				}
				if walk(child, depth+1) {
					return true
				}
			}
		}
		return false
	}
	return walk(root, 0)
}

func toTaskObjects(raw any, limit int) []map[string]any {
	items, _ := raw.([]any)
	if len(items) > limit {
		items = items[:limit]
	}
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if object, ok := item.(map[string]any); ok {
			out = append(out, object)
		}
	}
	return out
}
