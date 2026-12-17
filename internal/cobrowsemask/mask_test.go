package cobrowsemask

import (
	"errors"
	"strings"
	"testing"
)

func syntheticFrameTree() map[string]any {
	return map[string]any{"frameTree": map[string]any{"frame": map[string]any{
		"id": "synthetic-frame", "loaderId": "synthetic-loader",
	}}}
}

func TestInstallGuardsCurrentAndFutureDocuments(t *testing.T) {
	var methods []string
	call := func(method string, params map[string]any) (map[string]any, error) {
		methods = append(methods, method)
		if method == "Page.getFrameTree" {
			return syntheticFrameTree(), nil
		}
		if method == "Page.addScriptToEvaluateOnNewDocument" {
			source, _ := params["source"].(string)
			world, _ := params["worldName"].(string)
			if !strings.Contains(source, "__citadelCaptureMaskInstalled_") || params["runImmediately"] != true || !strings.HasPrefix(world, "citadel-capture-mask-") {
				t.Fatal("future-document mask was not installed immediately")
			}
			return map[string]any{"identifier": "synthetic"}, nil
		}
		if method == "Page.createIsolatedWorld" {
			return map[string]any{"executionContextId": 7}, nil
		}
		if method == "Runtime.evaluate" {
			if params["contextId"] != 7 {
				t.Fatal("mask did not run in isolated world")
			}
			return map[string]any{"result": map[string]any{"type": "undefined"}}, nil
		}
		if method == "DOM.getDocument" {
			if params["pierce"] != true || params["depth"] != -1 {
				t.Fatal("closed-root scan did not pierce the current document")
			}
			return map[string]any{"root": map[string]any{"nodeName": "#document"}}, nil
		}
		return map[string]any{}, nil
	}
	if _, err := Install(call); err != nil {
		t.Fatal(err)
	}
	if strings.Join(methods, ",") != "Page.enable,Page.getFrameTree,Page.addScriptToEvaluateOnNewDocument,Page.getFrameTree,Page.createIsolatedWorld,Runtime.evaluate,Page.getFrameTree,DOM.getDocument" {
		t.Fatalf("capture mask order = %v", methods)
	}
	for _, selector := range []string{`const selector = 'input'`, `one-time-code`, `attributeFilter: ['type'`} {
		if !strings.Contains(Script, selector) {
			t.Fatalf("mask lacks %s", selector)
		}
	}
}

func TestConnectionsUseDistinctMaskWorldsAndStopObservers(t *testing.T) {
	var worlds []string
	stops := 0
	removes := 0
	call := func(method string, params map[string]any) (map[string]any, error) {
		switch method {
		case "Page.getFrameTree":
			return syntheticFrameTree(), nil
		case "Page.addScriptToEvaluateOnNewDocument":
			worlds = append(worlds, params["worldName"].(string))
			return map[string]any{"identifier": "synthetic"}, nil
		case "Page.removeScriptToEvaluateOnNewDocument":
			removes++
			return map[string]any{}, nil
		case "Page.createIsolatedWorld":
			return map[string]any{"executionContextId": 7}, nil
		case "Runtime.evaluate":
			if expression, _ := params["expression"].(string); strings.Contains(expression, ".stop?.()") {
				if params["contextId"] != 7 {
					t.Fatal("observer cleanup used the wrong context")
				}
				stops++
			}
			return map[string]any{"result": map[string]any{"type": "undefined"}}, nil
		case "DOM.getDocument":
			return map[string]any{"root": map[string]any{"nodeName": "#document"}}, nil
		default:
			return map[string]any{}, nil
		}
	}
	first, err := Install(call)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Install(call)
	if err != nil {
		t.Fatal(err)
	}
	if len(worlds) != 2 || worlds[0] == worlds[1] {
		t.Fatalf("connections shared a mask world: %v", worlds)
	}
	first.Stop(call)
	first.Stop(call)
	second.Stop(call)
	if stops != 2 || removes != 2 {
		t.Fatalf("observer cleanup ran %d times and registration removal %d times, want once per connection", stops, removes)
	}
}

func TestInstallMasksVerifiedChildFrame(t *testing.T) {
	frameTree := map[string]any{"frameTree": map[string]any{
		"frame":       map[string]any{"id": "synthetic-parent", "loaderId": "parent-loader", "securityOrigin": "https://synthetic.invalid"},
		"childFrames": []any{map[string]any{"frame": map[string]any{"id": "synthetic-child", "loaderId": "child-loader", "securityOrigin": "https://synthetic.invalid"}}},
	}}
	var worlds []string
	call := func(method string, params map[string]any) (map[string]any, error) {
		switch method {
		case "Page.getFrameTree":
			return frameTree, nil
		case "Page.addScriptToEvaluateOnNewDocument":
			return map[string]any{"identifier": "synthetic"}, nil
		case "Page.createIsolatedWorld":
			worlds = append(worlds, params["frameId"].(string))
			return map[string]any{"executionContextId": len(worlds)}, nil
		case "Runtime.evaluate":
			return map[string]any{"result": map[string]any{"type": "undefined"}}, nil
		case "DOM.getDocument":
			return map[string]any{"root": map[string]any{"nodeName": "#document", "children": []any{
				map[string]any{"nodeName": "IFRAME", "frameId": "synthetic-child", "contentDocument": map[string]any{"nodeName": "#document"}},
			}}}, nil
		default:
			return map[string]any{}, nil
		}
	}
	if _, err := Install(call); err != nil {
		t.Fatal(err)
	}
	if strings.Join(worlds, ",") != "synthetic-parent,synthetic-child" {
		t.Fatalf("masked worlds = %v", worlds)
	}
}

func TestInstallAllowsCrossOriginChildFrame(t *testing.T) {
	frameTree := map[string]any{"frameTree": map[string]any{
		"frame":       map[string]any{"id": "synthetic-parent", "loaderId": "parent-loader", "securityOrigin": "https://parent.invalid"},
		"childFrames": []any{map[string]any{"frame": map[string]any{"id": "synthetic-child", "loaderId": "child-loader", "securityOrigin": "https://child.invalid"}}},
	}}
	var worlds int
	_, err := Install(func(method string, params map[string]any) (map[string]any, error) {
		switch method {
		case "Page.getFrameTree":
			return frameTree, nil
		case "Page.addScriptToEvaluateOnNewDocument":
			return map[string]any{"identifier": "synthetic"}, nil
		case "Page.createIsolatedWorld":
			worlds++
			return map[string]any{"executionContextId": 7}, nil
		case "Runtime.evaluate":
			return map[string]any{"result": map[string]any{"type": "undefined"}}, nil
		case "DOM.getDocument":
			return map[string]any{"root": map[string]any{"nodeName": "#document", "children": []any{
				map[string]any{"nodeName": "IFRAME", "frameId": "synthetic-child"},
			}}}, nil
		default:
			return map[string]any{}, nil
		}
	})
	if err != nil || worlds != 1 {
		t.Fatalf("cross-origin frame refused or masked: worlds=%d err=%v", worlds, err)
	}
}

func TestInstallMarkerIsDocumentSpecific(t *testing.T) {
	loader := "synthetic-loader-one"
	var installed []string
	call := func(method string, params map[string]any) (map[string]any, error) {
		switch method {
		case "Page.getFrameTree":
			return map[string]any{"frameTree": map[string]any{"frame": map[string]any{
				"id": "synthetic-document-specific-frame", "loaderId": loader,
			}}}, nil
		case "Page.addScriptToEvaluateOnNewDocument":
			installed = append(installed, params["source"].(string))
			return map[string]any{"identifier": "synthetic"}, nil
		case "Page.createIsolatedWorld":
			return map[string]any{"executionContextId": 7}, nil
		case "Runtime.evaluate":
			return map[string]any{"result": map[string]any{"type": "undefined"}}, nil
		case "DOM.getDocument":
			return map[string]any{"root": map[string]any{"nodeName": "#document"}}, nil
		default:
			return map[string]any{}, nil
		}
	}
	for range 2 {
		if _, err := Install(call); err != nil {
			t.Fatal(err)
		}
	}
	loader = "synthetic-loader-two"
	if _, err := Install(call); err != nil {
		t.Fatal(err)
	}
	if len(installed) != 3 || installed[0] != installed[1] || installed[1] == installed[2] {
		t.Fatal("mask marker must be stable within a document and fresh after navigation")
	}
	if strings.Contains(installed[0], "if (window.__citadelCaptureMaskInstalled)") {
		t.Fatal("page-controlled public marker still guards the observer")
	}
}

func TestInstallAllowsUnreachableEmbeddedContent(t *testing.T) {
	for _, name := range []string{"OBJECT", "EMBED"} {
		_, err := Install(func(method string, _ map[string]any) (map[string]any, error) {
			switch method {
			case "Page.getFrameTree":
				return syntheticFrameTree(), nil
			case "Page.addScriptToEvaluateOnNewDocument":
				return map[string]any{"identifier": "synthetic"}, nil
			case "Page.createIsolatedWorld":
				return map[string]any{"executionContextId": 7}, nil
			case "Runtime.evaluate":
				return map[string]any{"result": map[string]any{"type": "undefined"}}, nil
			case "DOM.getDocument":
				return map[string]any{"root": map[string]any{"children": []any{map[string]any{"nodeName": name}}}}, nil
			default:
				return map[string]any{}, nil
			}
		})
		if err != nil {
			t.Fatalf("capture refused an unreachable %s element: %v", name, err)
		}
	}
}

func TestPDFPluginClosedRootDoesNotRefuseCapture(t *testing.T) {
	dom := map[string]any{"root": map[string]any{"nodeName": "#document", "children": []any{
		map[string]any{"nodeName": "EMBED", "attributes": []any{"type", "application/pdf"},
			"shadowRoots": []any{map[string]any{"shadowRootType": "closed"}}},
	}}}
	if !captureTreeSafe(dom, map[string]string{}, false, make(map[int]struct{})) {
		t.Fatal("PDF plugin root refused capture")
	}
}

func TestInstallVerifiesSameOriginObjectDocument(t *testing.T) {
	frameTree := map[string]any{"frameTree": map[string]any{
		"frame":       map[string]any{"id": "synthetic-parent", "loaderId": "parent-loader", "securityOrigin": "https://synthetic.invalid"},
		"childFrames": []any{map[string]any{"frame": map[string]any{"id": "synthetic-object", "loaderId": "object-loader", "securityOrigin": "https://synthetic.invalid"}}},
	}}
	var worlds []string
	_, err := Install(func(method string, params map[string]any) (map[string]any, error) {
		switch method {
		case "Page.getFrameTree":
			return frameTree, nil
		case "Page.addScriptToEvaluateOnNewDocument":
			return map[string]any{"identifier": "synthetic"}, nil
		case "Page.createIsolatedWorld":
			worlds = append(worlds, params["frameId"].(string))
			return map[string]any{"executionContextId": len(worlds)}, nil
		case "Runtime.evaluate":
			return map[string]any{"result": map[string]any{"type": "undefined"}}, nil
		case "DOM.getDocument":
			return map[string]any{"root": map[string]any{"nodeName": "#document", "children": []any{
				map[string]any{"nodeName": "OBJECT", "frameId": "synthetic-object", "contentDocument": map[string]any{"nodeName": "#document"}},
			}}}, nil
		default:
			return map[string]any{}, nil
		}
	})
	if err != nil || strings.Join(worlds, ",") != "synthetic-parent,synthetic-object" {
		t.Fatalf("same-origin object was not masked: worlds=%v err=%v", worlds, err)
	}
}

func TestScanRefreshesOpenRootAttachedAfterHostInsertion(t *testing.T) {
	lateRoot := false
	var evaluations int
	call := func(method string, _ map[string]any) (map[string]any, error) {
		switch method {
		case "Page.getFrameTree":
			return map[string]any{"frameTree": map[string]any{"frame": map[string]any{
				"id": "synthetic-late-root", "loaderId": "synthetic-loader",
			}}}, nil
		case "Page.addScriptToEvaluateOnNewDocument":
			return map[string]any{"identifier": "synthetic"}, nil
		case "Page.createIsolatedWorld":
			return map[string]any{"executionContextId": 7}, nil
		case "Runtime.evaluate":
			evaluations++
			return map[string]any{"result": map[string]any{"type": "undefined"}}, nil
		case "DOM.getDocument":
			root := map[string]any{"nodeName": "#document"}
			if lateRoot {
				root["shadowRoots"] = []any{map[string]any{"nodeId": 19, "shadowRootType": "open"}}
			}
			return map[string]any{"root": root}, nil
		default:
			return map[string]any{}, nil
		}
	}
	guard, err := Install(call)
	if err != nil {
		t.Fatal(err)
	}
	lateRoot = true
	if err := guard.Scan(call); !errors.Is(err, ErrMaskNeedsRefresh) {
		t.Fatalf("late root scan = %v, want refresh", err)
	}
	if err := guard.Verify(call); err != nil || evaluations != 2 {
		t.Fatalf("late root was not remasked: evaluations=%d err=%v", evaluations, err)
	}
	if err := guard.Scan(call); err != nil {
		t.Fatalf("verified late root was rejected: %v", err)
	}
}

func TestInstallRefusesExistingClosedShadowRoot(t *testing.T) {
	_, err := Install(func(method string, _ map[string]any) (map[string]any, error) {
		switch method {
		case "Page.getFrameTree":
			return map[string]any{"frameTree": map[string]any{"frame": map[string]any{
				"id": "synthetic-existing-closed", "loaderId": "synthetic-loader",
			}}}, nil
		case "Page.addScriptToEvaluateOnNewDocument":
			return map[string]any{"identifier": "synthetic"}, nil
		case "Page.createIsolatedWorld":
			return map[string]any{"executionContextId": 7}, nil
		case "Runtime.evaluate":
			return map[string]any{"result": map[string]any{"type": "undefined"}}, nil
		case "DOM.getDocument":
			return map[string]any{"root": map[string]any{"children": []any{
				map[string]any{"shadowRoots": []any{map[string]any{"shadowRootType": "closed"}}},
			}}}, nil
		default:
			return map[string]any{}, nil
		}
	})
	if err == nil {
		t.Fatal("capture accepted an existing closed shadow root")
	}
}

func TestInstallAllowsLateClosedRootAcrossCaptureConnections(t *testing.T) {
	loader := "synthetic-first-loader"
	closed := false
	call := func(method string, _ map[string]any) (map[string]any, error) {
		switch method {
		case "Page.getFrameTree":
			return map[string]any{"frameTree": map[string]any{"frame": map[string]any{
				"id": "synthetic-late-closed-across-connections", "loaderId": loader,
			}}}, nil
		case "Page.addScriptToEvaluateOnNewDocument":
			return map[string]any{"identifier": "synthetic"}, nil
		case "Page.createIsolatedWorld":
			return map[string]any{"executionContextId": 7}, nil
		case "Runtime.evaluate":
			return map[string]any{"result": map[string]any{"type": "undefined"}}, nil
		case "DOM.getDocument":
			root := map[string]any{"nodeName": "#document"}
			if closed {
				root["children"] = []any{map[string]any{"shadowRoots": []any{map[string]any{"shadowRootType": "closed"}}}}
			}
			return map[string]any{"root": root}, nil
		default:
			return map[string]any{}, nil
		}
	}
	if _, err := Install(call); err != nil {
		t.Fatal(err)
	}
	closed = true
	if _, err := Install(call); err != nil {
		t.Fatalf("later capture refused late closed root: %v", err)
	}
	loader = "synthetic-new-document"
	if _, err := Install(call); err == nil {
		t.Fatal("new document with preexisting closed root was captured")
	}
}

func TestInstallRefusesFailedMask(t *testing.T) {
	for _, failed := range []string{"Page.enable", "Page.getFrameTree", "Page.addScriptToEvaluateOnNewDocument", "Page.createIsolatedWorld", "Runtime.evaluate"} {
		t.Run(failed, func(t *testing.T) {
			_, err := Install(func(method string, _ map[string]any) (map[string]any, error) {
				if method == failed {
					return nil, errors.New("synthetic CDP failure")
				}
				if method == "Page.getFrameTree" {
					return syntheticFrameTree(), nil
				}
				if method == "Page.createIsolatedWorld" {
					return map[string]any{"executionContextId": 7}, nil
				}
				if method == "Page.addScriptToEvaluateOnNewDocument" {
					return map[string]any{"identifier": "synthetic"}, nil
				}
				return map[string]any{}, nil
			})
			if err == nil {
				t.Fatal("capture must fail closed")
			}
		})
	}
	if _, err := Install(func(method string, _ map[string]any) (map[string]any, error) {
		if method == "Page.getFrameTree" {
			return syntheticFrameTree(), nil
		}
		if method == "Page.addScriptToEvaluateOnNewDocument" {
			return map[string]any{"identifier": "synthetic"}, nil
		}
		if method == "Page.createIsolatedWorld" {
			return map[string]any{"executionContextId": 7}, nil
		}
		if method == "Runtime.evaluate" {
			return map[string]any{"exceptionDetails": map[string]any{"text": "synthetic"}}, nil
		}
		return map[string]any{}, nil
	}); err == nil {
		t.Fatal("script exception must refuse capture")
	}
}
