package platform

import (
	"errors"
	"strings"
	"testing"
)

type extractFrameCDP struct {
	frameID string
	loader  string
	calls   []string
	expr    string
	context any
	value   any
}

func (f *extractFrameCDP) Call(method string, params map[string]any) (map[string]any, error) {
	f.calls = append(f.calls, method)
	switch method {
	case "Page.getFrameTree":
		return map[string]any{"frameTree": map[string]any{
			"frame": map[string]any{"id": "root", "loaderId": "root-loader"},
			"childFrames": []any{map[string]any{"frame": map[string]any{
				"id": f.frameID, "name": "questions", "loaderId": f.loader,
			}}},
		}}, nil
	case "DOM.getDocument":
		return map[string]any{"root": map[string]any{"nodeId": float64(1)}}, nil
	case "DOM.querySelector":
		if params["selector"] != "dialog[open] iframe" {
			return map[string]any{"nodeId": float64(0)}, nil
		}
		return map[string]any{"nodeId": float64(2)}, nil
	case "DOM.describeNode":
		return map[string]any{"node": map[string]any{"nodeName": "IFRAME", "frameId": f.frameID}}, nil
	case "Page.createIsolatedWorld":
		if params["frameId"] != f.frameID {
			return nil, ErrTargetChanged
		}
		return map[string]any{"executionContextId": float64(7)}, nil
	case "Runtime.evaluate":
		f.expr, _ = params["expression"].(string)
		f.context = params["contextId"]
		return map[string]any{"result": map[string]any{"value": f.value}}, nil
	}
	return nil, errors.New("unexpected CDP method")
}

func TestExtractIframeByDialogSelector(t *testing.T) {
	f := &extractFrameCDP{frameID: "child", loader: "loader", value: map[string]any{
		"text": "Questionnaire", "attrs": map[string]any{"id": "form"}, "truncated": true,
	}}
	got, err := extractElementInFrame(f, "dialog[open] iframe", "body", []string{"id"}, 128)
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != "Questionnaire" || got.Attrs["id"] != "form" || !got.Truncated || f.context != 7 {
		t.Fatalf("result=%+v context=%v", got, f.context)
	}
	if !strings.Contains(f.expr, "var max = 128;") || !strings.Contains(f.expr, "isPassword") {
		t.Fatalf("frame extraction lost the bound or password guard: %s", f.expr)
	}
}

func TestExtractIframeByIndexAndName(t *testing.T) {
	for _, frame := range []string{"0", "questions", "child"} {
		f := &extractFrameCDP{frameID: "child", loader: "loader", value: map[string]any{"text": "Q"}}
		got, err := extractElementInFrame(f, frame, "body", nil, 64)
		if err != nil || got.Text != "Q" {
			t.Fatalf("frame %q: got %+v, err %v", frame, got, err)
		}
	}
}

func TestExtractIframeRefusesPasswordValue(t *testing.T) {
	f := &extractFrameCDP{frameID: "child", loader: "loader", value: map[string]any{"password": true}}
	if _, err := extractElementInFrame(f, "questions", "input", []string{"value"}, 64); !errors.Is(err, ErrPasswordValue) {
		t.Fatalf("password read: %v", err)
	}
}

func TestExtractIframeRejectsMissingFrame(t *testing.T) {
	f := &extractFrameCDP{frameID: "child", loader: "loader", value: map[string]any{"text": "Q"}}
	if _, err := extractElementInFrame(f, "2", "body", nil, 64); err == nil {
		t.Fatal("missing frame index was accepted")
	}
	if _, err := extractElementInFrame(f, "dialog iframe", "body", nil, 64); err == nil {
		t.Fatal("missing frame selector was accepted")
	}
}

func TestExtractIframeManagerBoundsDefaultRead(t *testing.T) {
	m, st, fake := startSessionOnFakeCDP(t)
	fake.mu.Lock()
	fake.requireSameWorldConn = true
	fake.custom = func(method string, params map[string]any) (map[string]any, bool) {
		if method == "Page.getFrameTree" {
			return map[string]any{"frameTree": map[string]any{
				"frame":       map[string]any{"id": "root", "loaderId": "root-loader"},
				"childFrames": []any{map[string]any{"frame": map[string]any{"id": "child", "name": "questions", "loaderId": "child-loader"}}},
			}}, true
		}
		return nil, false
	}
	fake.evaluateValue = func(expr string) any { return map[string]any{"text": "Questionnaire"} }
	fake.mu.Unlock()

	got, _, err := m.ExtractTargetFrameBounded(st.ID, "", "questions", "body", nil, 0)
	if err != nil || got.Text != "Questionnaire" {
		t.Fatalf("frame read = %+v, %v", got, err)
	}
	calls := fake.callsFor("Runtime.evaluate")
	if len(calls) == 0 {
		t.Fatal("frame extraction never evaluated")
	}
	expr, _ := calls[len(calls)-1].Params["expression"].(string)
	if !strings.Contains(expr, "var max = 16384;") {
		t.Fatalf("unbounded frame read: %s", expr)
	}
}
