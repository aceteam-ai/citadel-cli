package platform

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ExtractTargetFrameBounded reads a selector inside an explicitly selected
// iframe. An empty frame retains the existing top-document contract.
func (m *CobrowseSessionManager) ExtractTargetFrameBounded(id, target, frame, selector string, attrs []string, maxChars int) (ExtractResult, CobrowseTarget, error) {
	if frame == "" {
		return m.ExtractTargetBounded(id, target, selector, attrs, maxChars)
	}
	if len(frame) > 256 || strings.TrimSpace(frame) == "" {
		return ExtractResult{}, CobrowseTarget{}, fmt.Errorf("invalid iframe identifier or selector")
	}
	// A frame read is always clipped in the renderer, before content crosses
	// CDP. The server's matching response limit is 16 KiB.
	if maxChars <= 0 || maxChars > 16_384 {
		maxChars = 16_384
	}
	s, err := m.sessionForAction(id)
	if err != nil {
		return ExtractResult{}, CobrowseTarget{}, err
	}
	p, info, err := s.pinRead(target)
	if err != nil {
		return ExtractResult{}, info, err
	}
	if err = p.check(); err != nil {
		return ExtractResult{}, info, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := openCDPConn(ctx, p)
	if err != nil {
		return ExtractResult{}, info, err
	}
	defer conn.Close()
	result, err := extractElementInFrame(conn, frame, selector, attrs, maxChars)
	if err != nil {
		return ExtractResult{}, info, err
	}
	if err = p.check(); err != nil {
		return ExtractResult{}, info, err
	}
	return result, info, nil
}

func extractElementInFrame(c cdpCaller, frame, selector string, attrs []string, maxChars int) (ExtractResult, error) {
	tree, err := c.Call("Page.getFrameTree", nil)
	if err != nil {
		return ExtractResult{}, err
	}
	frameID, err := resolveExtractFrame(c, tree, frame)
	if err != nil {
		return ExtractResult{}, err
	}
	loader := extractFrameLoader(tree, frameID)
	if loader == "" {
		return ExtractResult{}, ErrTargetChanged
	}
	world, err := c.Call("Page.createIsolatedWorld", map[string]any{"frameId": frameID, "worldName": "citadel-extract"})
	if err != nil {
		return ExtractResult{}, fmt.Errorf("iframe cannot be read through this browser target: %w", err)
	}
	contextID, ok := world["executionContextId"].(float64)
	if !ok || contextID <= 0 || contextID != float64(int(contextID)) {
		return ExtractResult{}, ErrTargetChanged
	}
	expr, err := boundedExtractExpression(selector, attrs, maxChars)
	if err != nil {
		return ExtractResult{}, err
	}
	res, err := c.Call("Runtime.evaluate", map[string]any{"expression": expr, "contextId": int(contextID), "returnByValue": true, "awaitPromise": false})
	if err != nil {
		return ExtractResult{}, err
	}
	if res["exceptionDetails"] != nil {
		return ExtractResult{}, fmt.Errorf("iframe extraction failed")
	}
	remote, _ := res["result"].(map[string]any)
	value, err := decodeExtractValue(selector, remote["value"])
	if err != nil {
		return ExtractResult{}, err
	}
	after, err := c.Call("Page.getFrameTree", nil)
	if err != nil {
		return ExtractResult{}, err
	}
	if extractFrameLoader(after, frameID) != loader {
		return ExtractResult{}, ErrTargetChanged
	}
	return value, nil
}

func resolveExtractFrame(c cdpCaller, tree map[string]any, frame string) (string, error) {
	root, _ := tree["frameTree"].(map[string]any)
	if root == nil {
		return "", ErrTargetChanged
	}
	if index, err := strconv.Atoi(frame); err == nil {
		children, _ := root["childFrames"].([]any)
		if index < 0 || index >= len(children) {
			return "", fmt.Errorf("iframe index is out of range")
		}
		child, _ := children[index].(map[string]any)
		fr, _ := child["frame"].(map[string]any)
		id, _ := fr["id"].(string)
		if id == "" {
			return "", ErrTargetChanged
		}
		return id, nil
	}
	// A name or CDP frame id may identify a nested frame without relying on
	// its position in the frame tree.
	var matches []string
	var walk func(map[string]any)
	walk = func(node map[string]any) {
		fr, _ := node["frame"].(map[string]any)
		id, _ := fr["id"].(string)
		name, _ := fr["name"].(string)
		if id != "" && id != rootFrameID(tree) && (id == frame || name == frame) {
			matches = append(matches, id)
		}
		children, _ := node["childFrames"].([]any)
		for _, child := range children {
			if next, ok := child.(map[string]any); ok {
				walk(next)
			}
		}
	}
	walk(root)
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("iframe name is ambiguous")
	}
	// CSS selectors resolve to the browser's frame id, so this also works for
	// an unnamed iframe inside an open dialog.
	doc, err := c.Call("DOM.getDocument", map[string]any{"depth": 0})
	if err != nil {
		return "", err
	}
	node, _ := doc["root"].(map[string]any)
	rootID, _ := node["nodeId"].(float64)
	if rootID <= 0 {
		return "", ErrTargetChanged
	}
	selected, err := c.Call("DOM.querySelector", map[string]any{"nodeId": int(rootID), "selector": frame})
	if err != nil {
		return "", fmt.Errorf("invalid iframe selector: %w", err)
	}
	nodeID, _ := selected["nodeId"].(float64)
	if nodeID <= 0 {
		return "", fmt.Errorf("no iframe matches frame selector")
	}
	described, err := c.Call("DOM.describeNode", map[string]any{"nodeId": int(nodeID)})
	if err != nil {
		return "", err
	}
	n, _ := described["node"].(map[string]any)
	name, _ := n["nodeName"].(string)
	id, _ := n["frameId"].(string)
	if id == "" || (name != "IFRAME" && name != "FRAME") || extractFrameLoader(tree, id) == "" {
		return "", fmt.Errorf("frame selector does not identify a live iframe")
	}
	return id, nil
}

func extractFrameLoader(tree map[string]any, id string) string {
	var loader string
	var walk func(map[string]any)
	walk = func(node map[string]any) {
		fr, _ := node["frame"].(map[string]any)
		if got, _ := fr["id"].(string); got == id {
			loader, _ = fr["loaderId"].(string)
			return
		}
		children, _ := node["childFrames"].([]any)
		for _, child := range children {
			if next, ok := child.(map[string]any); ok && loader == "" {
				walk(next)
			}
		}
	}
	if root, ok := tree["frameTree"].(map[string]any); ok {
		walk(root)
	}
	return strings.TrimSpace(loader)
}
