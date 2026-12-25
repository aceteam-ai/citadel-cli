package platform

import (
	"fmt"
	"math"
	"strings"
)

func (m *CobrowseSessionManager) SelectFrame(id, frame, selector, value, label string) (SelectResult, error) {
	return m.SelectOnSite(id, frame, selector, value, label, "")
}

type actionFrame struct {
	id        string
	loader    string
	contextID int
}

func validateActionFrame(frame string) error {
	if frame != "" && (len(frame) > 256 || strings.TrimSpace(frame) == "") {
		return fmt.Errorf("invalid iframe identifier or selector")
	}
	return nil
}

// prepareActionFrame makes an isolated world in the frame selector names; an
// empty selector is the top document.
func prepareActionFrame(c cdpCaller, selector string) (actionFrame, error) {
	if err := validateActionFrame(selector); err != nil {
		return actionFrame{}, err
	}
	tree, err := c.Call("Page.getFrameTree", nil)
	if err != nil {
		return actionFrame{}, err
	}
	id := rootFrameID(tree)
	if selector != "" {
		if id, err = resolveExtractFrame(c, tree, selector); err != nil {
			return actionFrame{}, err
		}
	}
	loader := extractFrameLoader(tree, id)
	if loader == "" {
		return actionFrame{}, ErrTargetChanged
	}
	world, err := c.Call("Page.createIsolatedWorld", map[string]any{"frameId": id, "worldName": "citadel-action"})
	if err != nil {
		return actionFrame{}, fmt.Errorf("iframe cannot be acted on through this browser target: %w", err)
	}
	contextID, ok := world["executionContextId"].(float64)
	if !ok || contextID <= 0 || contextID != math.Trunc(contextID) {
		return actionFrame{}, ErrTargetChanged
	}
	return actionFrame{id: id, loader: loader, contextID: int(contextID)}, nil
}

func (f actionFrame) check(c cdpCaller) error {
	tree, err := c.Call("Page.getFrameTree", nil)
	if err != nil {
		return err
	}
	if extractFrameLoader(tree, f.id) != f.loader {
		return ErrTargetChanged
	}
	return nil
}

type frameCaller struct {
	cdpCaller
	contextID int
}

func (f frameCaller) Call(method string, params map[string]any) (map[string]any, error) {
	if method == "Runtime.evaluate" {
		copy := make(map[string]any, len(params)+1)
		for k, v := range params {
			copy[k] = v
		}
		copy["contextId"] = f.contextID
		params = copy
	}
	return f.cdpCaller.Call(method, params)
}

// frameClickPoint maps an in-frame selector to a point in the page viewport.
// For now only direct child frames can be clicked; nested frame coordinates
// need a separate owner-chain mapping and fail closed here.
func frameClickPoint(c cdpCaller, f actionFrame, selector string) (float64, float64, error) {
	return framePagePoint(c, f, func() (float64, float64, error) {
		return resolveSelectorCenterOn(frameCaller{c, f.contextID}, selector)
	})
}

// framePagePoint maps the in-frame point locate returns, which runs after the
// iframe was scrolled into view.
func framePagePoint(c cdpCaller, f actionFrame, locate func() (float64, float64, error)) (float64, float64, error) {
	tree, err := c.Call("Page.getFrameTree", nil)
	if err != nil {
		return 0, 0, err
	}
	root, _ := tree["frameTree"].(map[string]any)
	children, _ := root["childFrames"].([]any)
	direct := false
	for _, child := range children {
		node, _ := child.(map[string]any)
		frame, _ := node["frame"].(map[string]any)
		if frame["id"] == f.id {
			direct = true
		}
	}
	if !direct || extractFrameLoader(tree, f.id) != f.loader {
		return 0, 0, ErrTargetChanged
	}
	owner, err := c.Call("DOM.getFrameOwner", map[string]any{"frameId": f.id})
	if err != nil {
		return 0, 0, err
	}
	backend, _ := owner["backendNodeId"].(float64)
	if backend <= 0 {
		return 0, 0, ErrTargetChanged
	}
	ref := map[string]any{"backendNodeId": int(backend)}
	if _, err := c.Call("DOM.scrollIntoViewIfNeeded", ref); err != nil {
		return 0, 0, err
	}
	localX, localY, err := locate()
	if err != nil {
		return 0, 0, err
	}
	size, err := evaluateOn(frameCaller{c, f.contextID}, `({w:innerWidth,h:innerHeight})`, false)
	if err != nil {
		return 0, 0, err
	}
	dim, _ := size.(map[string]any)
	w, _ := dim["w"].(float64)
	h, _ := dim["h"].(float64)
	box, err := c.Call("DOM.getBoxModel", ref)
	if err != nil {
		return 0, 0, err
	}
	model, _ := box["model"].(map[string]any)
	quad, _ := model["content"].([]any)
	if w <= 0 || h <= 0 || len(quad) != 8 {
		return 0, 0, ErrTargetChanged
	}
	q := make([]float64, 8)
	for i, v := range quad {
		var ok bool
		q[i], ok = v.(float64)
		if !ok || math.IsNaN(q[i]) || math.IsInf(q[i], 0) {
			return 0, 0, ErrTargetChanged
		}
	}
	if !affineQuad(q) {
		return 0, 0, ErrTargetChanged
	}
	x := q[0] + localX/w*(q[2]-q[0]) + localY/h*(q[6]-q[0])
	y := q[1] + localX/w*(q[3]-q[1]) + localY/h*(q[7]-q[1])
	// The hit test runs in an isolated world: page script can replace
	// elementFromPoint in its own.
	top, err := prepareActionFrame(c, "")
	if err != nil {
		return 0, 0, err
	}
	resolved, err := c.Call("DOM.resolveNode", map[string]any{
		"backendNodeId": int(backend), "executionContextId": top.contextID,
	})
	if err != nil {
		return 0, 0, err
	}
	obj, _ := resolved["object"].(map[string]any)
	objectID, _ := obj["objectId"].(string)
	if objectID == "" {
		return 0, 0, ErrTargetChanged
	}
	hit, err := c.Call("Runtime.callFunctionOn", map[string]any{
		"objectId": objectID, "functionDeclaration": `function(x,y){return document.elementFromPoint(x,y)===this}`,
		"arguments": []any{map[string]any{"value": x}, map[string]any{"value": y}}, "returnByValue": true,
	})
	if err != nil {
		return 0, 0, err
	}
	result, _ := hit["result"].(map[string]any)
	if result["value"] != true {
		return 0, 0, ErrTargetChanged
	}
	if err := f.check(c); err != nil {
		return 0, 0, err
	}
	return x, y, nil
}

// affineQuad reports whether three corners of q are enough to map a point
// inside it. A perspective transform breaks that: the corners no longer form a
// parallelogram, and inner points shift. The shift grows with the frame's
// longest side over its area, so the tolerance does too; it keeps the error
// under a pixel. A quad with no area is refused.
func affineQuad(q []float64) bool {
	ax, ay, bx, by := q[2]-q[0], q[3]-q[1], q[6]-q[0], q[7]-q[1]
	skew := math.Hypot(q[0]+q[4]-q[2]-q[6], q[1]+q[5]-q[3]-q[7])
	longest := math.Max(math.Hypot(ax, ay), math.Hypot(bx, by))
	area := math.Abs(ax*by - ay*bx)
	return area > 0 && skew*longest*longest <= area
}
