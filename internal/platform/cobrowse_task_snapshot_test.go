package platform

import (
	"errors"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/cobrowsetask"
)

type taskSnapshotCaller struct {
	url      string
	password bool
	frames   bool
	shadow   bool
	extract  bool
	calls    []string
	params   map[string]any
}

func (f *taskSnapshotCaller) Call(method string, params map[string]any) (map[string]any, error) {
	f.calls = append(f.calls, method)
	switch method {
	case "Page.getFrameTree":
		tree := frameTreeResult([]fakeFrame{{ID: "R", URL: f.url}})
		if f.frames {
			tree["frameTree"].(map[string]any)["childFrames"] = []any{map[string]any{"frame": map[string]any{"id": "C"}}}
		}
		return tree, nil
	case "DOM.getDocument":
		root := map[string]any{"nodeName": "#document", "children": []any{}}
		if f.shadow {
			root["children"] = []any{map[string]any{"nodeName": "DIV", "shadowRoots": []any{map[string]any{"shadowRootType": "closed", "nodeName": "#shadow-root"}}}}
		}
		return map[string]any{"root": root}, nil
	case "Page.createIsolatedWorld":
		return map[string]any{"executionContextId": float64(7)}, nil
	case "Runtime.evaluate":
		f.params = params
		if f.extract {
			return map[string]any{"result": map[string]any{"value": map[string]any{"url": f.url, "text": "Ada"}}}, nil
		}
		return map[string]any{"result": map[string]any{"value": map[string]any{
			"url": f.url, "title": "People", "text": "Ada", "sensitive": f.password,
			"links":  []any{map[string]any{"text": "Ada", "href": "https://example.test/ada", "chrome": false}},
			"fields": []any{map[string]any{"label": "Search", "type": "text"}},
		}}}, nil
	}
	return nil, errors.New("unexpected CDP call")
}

func TestTaskSnapshotUsesFencedIsolatedWorld(t *testing.T) {
	f := &taskSnapshotCaller{url: "https://example.test/"}
	checks := 0
	snap, err := readTaskSnapshotOn(f, func() error { checks++; return nil })
	if err != nil || snap.URL != f.url || len(snap.Links) != 1 || len(snap.Fields) != 1 || checks != 4 ||
		f.params["contextId"] != 7 || strings.Join(f.calls, ",") != "Page.getFrameTree,DOM.getDocument,Page.createIsolatedWorld,Runtime.evaluate" {
		t.Fatalf("snapshot = %+v, error = %v, checks = %d, calls = %v", snap, err, checks, f.calls)
	}
	f.password = true
	if _, err := readTaskSnapshotOn(f, func() error { return nil }); !errors.Is(err, cobrowsetask.ErrNeedsHuman) {
		t.Fatalf("visible password field did not hand off: %v", err)
	}
	if _, err := readTaskSnapshotOn(f, func() error { return ErrHandedOff }); !errors.Is(err, ErrHandedOff) {
		t.Fatalf("driver fence was not preserved: %v", err)
	}
	f.password = false
	f.frames = true
	if _, err := readTaskSnapshotOn(f, func() error { return nil }); !errors.Is(err, cobrowsetask.ErrNeedsHuman) {
		t.Fatalf("iframe was not refused: %v", err)
	}
	f.frames, f.shadow = false, true
	if _, err := readTaskSnapshotOn(f, func() error { return nil }); !errors.Is(err, cobrowsetask.ErrNeedsHuman) {
		t.Fatalf("closed shadow root was not refused: %v", err)
	}
	f.shadow, f.extract = false, true
	obj, _, err := readTaskPageOn(f, func() error { return nil }, taskExtractScript("#visible"))
	if err != nil || obj["text"] != "Ada" || !strings.Contains(f.params["expression"].(string), "sensitiveField") || !strings.Contains(f.params["expression"].(string), "innerText") {
		t.Fatalf("isolated extract = %v, error = %v", obj, err)
	}
}
