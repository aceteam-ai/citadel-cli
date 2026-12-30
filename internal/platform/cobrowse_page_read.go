package platform

import "fmt"

// readMainFrame evaluates one read-only script in an isolated world of the
// active page's main frame, under the action budget. The page and the driver
// are checked again after every awaited call, so a handoff or a page change
// returns no content. The script must read synchronously and act on nothing.
func (m *CobrowseSessionManager) readMainFrame(id, world, script string) (any, error) {
	s, err := m.sessionForAction(id)
	if err != nil {
		return nil, err
	}
	budget, cancel := newActionBudget()
	defer cancel()
	p, err := s.pinActionCtx(budget.op)
	if err != nil {
		return nil, err
	}
	conn, err := openCDPConn(budget.act, p)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := s.fence(budget.op, p); err != nil {
		return nil, err
	}
	tree, err := conn.Call("Page.getFrameTree", nil)
	if err != nil {
		return nil, err
	}
	frameID := rootFrameID(tree)
	if frameID == "" {
		return nil, ErrTargetChanged
	}
	if err := s.fence(budget.op, p); err != nil {
		return nil, err
	}
	created, err := conn.Call("Page.createIsolatedWorld", map[string]any{"frameId": frameID, "worldName": world})
	if err != nil {
		return nil, err
	}
	contextID, ok := created["executionContextId"].(float64)
	if !ok || contextID <= 0 || contextID != float64(int(contextID)) {
		return nil, ErrTargetChanged
	}
	if err := s.fence(budget.op, p); err != nil {
		return nil, err
	}
	res, err := conn.Call("Runtime.evaluate", map[string]any{"expression": script, "contextId": int(contextID), "returnByValue": true, "awaitPromise": false})
	if err != nil {
		return nil, err
	}
	if err := s.fence(budget.op, p); err != nil {
		return nil, err
	}
	if res["exceptionDetails"] != nil {
		return nil, fmt.Errorf("the page could not be read")
	}
	remote, ok := res["result"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("the page could not be read")
	}
	return remote["value"], nil
}
