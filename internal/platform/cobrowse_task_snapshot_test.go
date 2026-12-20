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
	calls    []string
	params   map[string]any
}

func (f *taskSnapshotCaller) Call(method string, params map[string]any) (map[string]any, error) {
	f.calls = append(f.calls, method)
	switch method {
	case "Page.getFrameTree":
		return frameTreeResult([]fakeFrame{{ID: "R", URL: f.url}}), nil
	case "Page.createIsolatedWorld":
		return map[string]any{"executionContextId": float64(7)}, nil
	case "Runtime.evaluate":
		f.params = params
		return map[string]any{"result": map[string]any{"value": map[string]any{
			"url": f.url, "title": "People", "text": "Ada", "password": f.password,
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
	if err != nil || snap.URL != f.url || len(snap.Links) != 1 || len(snap.Fields) != 1 || checks != 3 ||
		f.params["contextId"] != 7 || strings.Join(f.calls, ",") != "Page.getFrameTree,Page.createIsolatedWorld,Runtime.evaluate" {
		t.Fatalf("snapshot = %+v, error = %v, checks = %d, calls = %v", snap, err, checks, f.calls)
	}
	f.password = true
	if _, err := readTaskSnapshotOn(f, func() error { return nil }); !errors.Is(err, cobrowsetask.ErrNeedsHuman) {
		t.Fatalf("visible password field did not hand off: %v", err)
	}
	if _, err := readTaskSnapshotOn(f, func() error { return ErrHandedOff }); !errors.Is(err, ErrHandedOff) {
		t.Fatalf("driver fence was not preserved: %v", err)
	}
}
