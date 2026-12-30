package platform

import (
	"errors"
	"math"
	"testing"
)

type framePointCDP struct {
	quad  []any
	calls map[string]map[string]any
}

func (f *framePointCDP) Call(method string, params map[string]any) (map[string]any, error) {
	f.calls[method] = params
	switch method {
	case "Page.getFrameTree":
		return map[string]any{"frameTree": map[string]any{
			"frame":       map[string]any{"id": "top", "loaderId": "top-loader"},
			"childFrames": []any{map[string]any{"frame": map[string]any{"id": "child", "loaderId": "child-loader"}}},
		}}, nil
	case "Page.createIsolatedWorld":
		return map[string]any{"executionContextId": float64(41)}, nil
	case "DOM.getFrameOwner":
		return map[string]any{"backendNodeId": float64(9)}, nil
	case "Runtime.evaluate":
		return map[string]any{"result": map[string]any{"value": map[string]any{"w": float64(100), "h": float64(100)}}}, nil
	case "DOM.getBoxModel":
		return map[string]any{"model": map[string]any{"content": f.quad}}, nil
	case "DOM.resolveNode":
		return map[string]any{"object": map[string]any{"objectId": "iframe"}}, nil
	case "Runtime.callFunctionOn":
		return map[string]any{"result": map[string]any{"value": true}}, nil
	}
	return map[string]any{}, nil
}

func TestFramePagePointAcceptsOnlyAffineFrames(t *testing.T) {
	for _, tc := range []struct {
		name string
		quad []any
		x, y float64
		ok   bool
	}{
		{"plain", []any{10., 20., 110., 20., 110., 120., 10., 120.}, 60, 70, true},
		{"skewed and rotated", []any{10., 20., 110., 40., 90., 140., -10., 120.}, 50, 80, true},
		{"float noise", []any{10., 20., 110., 20.0001, 110., 120., 10., 120.}, 60, 70, true},
		{"perspective", []any{30., 20., 90., 20., 110., 120., 10., 120.}, 0, 0, false},
		// Half a pixel at the corners still moves the middle of a long, thin
		// frame by many pixels.
		{"thin perspective", []any{0., 0., 1000., 0.25, 1000., 9.75, 0., 10.}, 0, 0, false},
		{"flat", []any{10., 20., 110., 20., 110., 20., 10., 20.}, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &framePointCDP{quad: tc.quad, calls: map[string]map[string]any{}}
			x, y, err := framePagePoint(c, actionFrame{id: "child", loader: "child-loader", contextID: 7},
				func() (float64, float64, error) { return 50, 50, nil })
			if !tc.ok {
				if !errors.Is(err, ErrTargetChanged) {
					t.Fatalf("got %v,%v, %v; want ErrTargetChanged", x, y, err)
				}
				return
			}
			if err != nil || math.Abs(x-tc.x) > 0.01 || math.Abs(y-tc.y) > 0.01 {
				t.Fatalf("got %v,%v, %v; want %v,%v", x, y, err, tc.x, tc.y)
			}
			// The page can replace elementFromPoint in its own world.
			if w := c.calls["Page.createIsolatedWorld"]; w["frameId"] != "top" {
				t.Fatalf("hit test world = %+v", w)
			}
			if r := c.calls["DOM.resolveNode"]; r["executionContextId"] != 41 {
				t.Fatalf("hit test ran outside the isolated world: %+v", r)
			}
		})
	}
}
