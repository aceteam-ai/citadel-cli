package platform

import (
	"context"
	"errors"
	"net/url"

	"github.com/aceteam-ai/citadel-cli/internal/cobrowsetask"
)

const taskSnapshotScript = `(function(){
	if (location.protocol !== "http:" && location.protocol !== "https:") return null;
	function visible(e) {
		var r = e.getBoundingClientRect(), s = getComputedStyle(e);
		return r.width > 0 && r.height > 0 && s.visibility !== "hidden" && s.display !== "none";
	}
	var links = [], fields = [], password = false;
	var anchors = document.querySelectorAll("a[href]");
	for (var i = 0; i < anchors.length && i < 512 && links.length < 128; i++) {
		var a = anchors[i];
		if (!visible(a) || a.querySelector("input,textarea,[contenteditable]")) continue;
		links.push({text: String(a.innerText || "").slice(0, 160), href: String(a.href || "").slice(0, 2048), chrome: !!a.closest("nav,header,[role=navigation]")});
	}
	var controls = document.querySelectorAll("input,textarea,select");
	if (controls.length > 512) return null;
	for (var j = 0; j < controls.length; j++) {
		var e = controls[j], type = String(e.type || e.tagName || "").toLowerCase();
		if (!visible(e)) continue;
		if (type === "password") { password = true; continue; }
		if (fields.length >= 64) continue;
		var label = e.getAttribute("aria-label") || (e.labels && e.labels[0] && e.labels[0].innerText) || e.placeholder || "";
		fields.push({label: String(label).slice(0, 160), type: type.slice(0, 32)});
	}
	return {url: location.href, title: document.title, text: String(document.body ? document.body.innerText : "").slice(0, 32768), links: links, fields: fields, password: password};
})()`

// TaskSnapshot reads only the active page, under the ordinary page and driver
// fences. A visible password control yields a human handoff instead of content.
func (m *CobrowseSessionManager) TaskSnapshot(ctx context.Context, id string) (cobrowsetask.Snapshot, error) {
	s, err := m.sessionForAction(id)
	if err != nil {
		return cobrowsetask.Snapshot{}, err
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
	refuse := errors.New("task page snapshot is unavailable")
	tree, err := c.Call("Page.getFrameTree", nil)
	if err != nil {
		return cobrowsetask.Snapshot{}, refuse
	}
	if err := fence(); err != nil {
		return cobrowsetask.Snapshot{}, err
	}
	frameID := rootFrameID(tree)
	ft, _ := tree["frameTree"].(map[string]any)
	frame, _ := ft["frame"].(map[string]any)
	rawURL, _ := frame["url"].(string)
	u, parseErr := url.Parse(rawURL)
	if frameID == "" || parseErr != nil || u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return cobrowsetask.Snapshot{}, refuse
	}
	w, err := c.Call("Page.createIsolatedWorld", map[string]any{"frameId": frameID, "worldName": "citadel-task-snapshot"})
	if err != nil {
		return cobrowsetask.Snapshot{}, refuse
	}
	if err := fence(); err != nil {
		return cobrowsetask.Snapshot{}, err
	}
	ctxID, ok := w["executionContextId"].(float64)
	if !ok || ctxID == 0 {
		return cobrowsetask.Snapshot{}, refuse
	}
	res, err := c.Call("Runtime.evaluate", map[string]any{"expression": taskSnapshotScript, "contextId": int(ctxID), "returnByValue": true})
	if err != nil || res["exceptionDetails"] != nil {
		return cobrowsetask.Snapshot{}, refuse
	}
	if err := fence(); err != nil {
		return cobrowsetask.Snapshot{}, err
	}
	remote, _ := res["result"].(map[string]any)
	obj, _ := remote["value"].(map[string]any)
	if obj == nil {
		return cobrowsetask.Snapshot{}, refuse
	}
	if password, _ := obj["password"].(bool); password {
		return cobrowsetask.Snapshot{}, cobrowsetask.ErrNeedsHuman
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
