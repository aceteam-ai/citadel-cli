package platform

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"
)

func (m *CobrowseSessionManager) SelectFrame(id, frame, selector, value, label string) (SelectResult, error) {
	if frame == "" {
		return m.Select(id, selector, value, label)
	}
	if err := validateActionFrame(frame); err != nil {
		return SelectResult{}, err
	}
	s, err := m.sessionForEffectAction(id)
	if err != nil {
		return SelectResult{}, err
	}
	p, err := s.pinAction()
	if err != nil {
		return SelectResult{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := openCDPConn(ctx, p)
	if err != nil {
		return SelectResult{}, err
	}
	defer conn.Close()
	frameRef, err := prepareActionFrame(conn, frame)
	if err != nil {
		return SelectResult{}, err
	}
	if err := p.check(); err != nil {
		return SelectResult{}, err
	}
	result, err := evaluateOn(frameCaller{conn, frameRef.contextID}, selectExpression(selector, value, label), false)
	if err != nil {
		return SelectResult{}, err
	}
	if err := frameRef.check(conn); err != nil {
		return SelectResult{}, err
	}
	if err := p.check(); err != nil {
		return SelectResult{}, err
	}
	return decodeSelectResult(result)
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

func prepareActionFrame(c cdpCaller, selector string) (actionFrame, error) {
	if err := validateActionFrame(selector); err != nil {
		return actionFrame{}, err
	}
	tree, err := c.Call("Page.getFrameTree", nil)
	if err != nil {
		return actionFrame{}, err
	}
	id, err := resolveExtractFrame(c, tree, selector)
	if err != nil {
		return actionFrame{}, err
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
	localX, localY, err := resolveSelectorCenterOn(frameCaller{c, f.contextID}, selector)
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
	x := q[0] + localX/w*(q[2]-q[0]) + localY/h*(q[6]-q[0])
	y := q[1] + localX/w*(q[3]-q[1]) + localY/h*(q[7]-q[1])
	resolved, err := c.Call("DOM.resolveNode", ref)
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
