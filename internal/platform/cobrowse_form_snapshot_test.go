package platform

import (
	"errors"
	"testing"
)

type snapshotCaller struct {
	calls                 []string
	params                map[string]map[string]any
	world                 any
	frame                 string
	fail                  string
	loader                string
	identity              float64
	hash                  string
	listeners             []any
	windowListeners       []any
	navigationListeners   []any
	navigationProbeError  bool
	navigationOverwritten bool
	navigationOwnNative   bool
	navigationOwnGet      map[string]any
	navigationGetter      string
	navigationClass       string
	missingPrototype      bool
	windowContext         any
	windowExpression      string
	evalError             error
	exception             bool
}

func (f *snapshotCaller) Call(method string, params map[string]any) (map[string]any, error) {
	f.calls = append(f.calls, method)
	if f.params == nil {
		f.params = map[string]map[string]any{}
	}
	f.params[method] = params
	if method == f.fail {
		return nil, errors.New("synthetic read failure")
	}
	switch method {
	case "Page.getFrameTree":
		result := frameTreeResult([]fakeFrame{{ID: f.frame, URL: "https://form.test"}})
		result["frameTree"].(map[string]any)["frame"].(map[string]any)["loaderId"] = f.loader
		return result, nil
	case "Page.createIsolatedWorld":
		return map[string]any{"executionContextId": f.world}, nil
	case "DOM.getDocument":
		return map[string]any{"root": map[string]any{"nodeId": 1.0}}, nil
	case "DOM.resolveNode":
		return map[string]any{"object": map[string]any{"objectId": "document"}}, nil
	case "DOMDebugger.getEventListeners":
		listeners := f.listeners
		if params["objectId"] == "window" {
			listeners = f.windowListeners
		} else if params["objectId"] == "navigation" {
			listeners = f.navigationListeners
		}
		if listeners == nil {
			listeners = []any{}
		}
		return map[string]any{"listeners": listeners}, nil
	case "Runtime.getProperties":
		if params["objectId"] == "window" {
			// The shapes below are what Chrome's Runtime.getProperties returns
			// for the window's own navigation property.
			accessorsOnly, _ := params["accessorPropertiesOnly"].(bool)
			properties := []any{map[string]any{"name": "document", "value": map[string]any{"type": "object", "className": "HTMLDocument"}, "isOwn": true}}
			class := f.navigationClass
			if class == "" {
				class = "Navigation"
			}
			switch {
			case f.navigationOverwritten && !accessorsOnly:
				// A page data property (window.navigation = fake) is a
				// plain value and is left out of the accessor listing.
				properties = append(properties, map[string]any{"name": "navigation", "value": map[string]any{
					"type": "object", "className": "Navigation", "description": "Navigation", "objectId": "page-navigation",
				}, "writable": true, "configurable": true, "enumerable": true, "isOwn": true})
			case f.navigationOwnNative:
				// V8 calls the native getter itself and reports its result
				// as the value, in both listings.
				properties = append(properties, map[string]any{"name": "navigation", "value": map[string]any{
					"type": "object", "className": class, "description": class, "objectId": "navigation",
				}, "writable": false, "configurable": true, "enumerable": true, "isOwn": true})
			case f.navigationOwnGet != nil:
				properties = append(properties, map[string]any{"name": "navigation", "get": f.navigationOwnGet, "set": map[string]any{
					"type": "function", "className": "Function", "description": "function set navigation() { [native code] }", "objectId": "native-setter",
				}, "configurable": true, "enumerable": true, "isOwn": true})
			}
			internals := []any{}
			if !f.missingPrototype {
				internals = append(internals, map[string]any{"name": "[[Prototype]]", "value": map[string]any{"objectId": "window-prototype"}})
			}
			return map[string]any{"result": properties, "internalProperties": internals}, nil
		}
		if params["objectId"] == "window-prototype" {
			description := f.navigationGetter
			if description == "" {
				description = "function get navigation() { [native code] }"
			}
			return map[string]any{"result": []any{map[string]any{"name": "navigation", "get": map[string]any{
				"type": "function", "className": "Function", "description": description, "objectId": "native-getter",
			}}}}, nil
		}
		panic("unexpected property object")
	case "Runtime.callFunctionOn":
		if params["objectId"] == "window" {
			if f.navigationProbeError {
				return nil, errors.New("Navigation getter failed")
			}
			class := f.navigationClass
			if class == "" {
				class = "Navigation"
			}
			return map[string]any{"result": map[string]any{"type": "object", "className": class, "objectId": "navigation"}}, nil
		}
		panic("unexpected call target")
	case "Runtime.evaluate":
		if params["expression"] == "this" || params["expression"] == "globalThis" {
			f.windowContext = params["contextId"]
			f.windowExpression, _ = params["expression"].(string)
			return map[string]any{"result": map[string]any{"objectId": "window", "className": "Window"}}, nil
		}
		if f.evalError != nil {
			return nil, f.evalError
		}
		if f.exception {
			return map[string]any{"exceptionDetails": map[string]any{"text": "synthetic exception"}, "result": map[string]any{"value": map[string]any{"resolved": true}}}, nil
		}
		identity, hash := f.identity, f.hash
		if identity == 0 {
			identity = 1
		}
		if hash == "" {
			hash = "bound"
		}
		return map[string]any{"result": map[string]any{"value": map[string]any{"resolved": true, "target_identity": identity, "content_hash": hash, "form_files": []any{map[string]any{"field": "att", "name": "invoice.txt", "size": 8.0, "type": "text/plain", "last_modified": 100.0}}}}}, nil
	}
	panic("unexpected CDP method")
}

func TestPageListenersAllowlist(t *testing.T) {
	for _, kind := range []string{"click", "mousedown", "pointermove", "mouseout", "focusin", "blur", "toggle", "change", "navigate", "unknown-event"} {
		f := &snapshotCaller{listeners: []any{map[string]any{"type": kind}}}
		if pageListenersAllowed(f) {
			t.Fatalf("%s listener was treated as inert", kind)
		}
	}
	for _, kind := range []string{"load", "error", "DOMContentLoaded", "readystatechange", "beforeunload", "unload", "pagehide", "pageshow", "visibilitychange", "resize", "scroll", "message", "storage", "online", "offline"} {
		f := &snapshotCaller{listeners: []any{map[string]any{"type": kind}}}
		if !pageListenersAllowed(f) {
			t.Fatalf("%s inert listener was refused", kind)
		}
	}
	f := &snapshotCaller{fail: "DOMDebugger.getEventListeners"}
	if pageListenersAllowed(f) {
		t.Fatal("a failed listener inspection was treated as safe")
	}
	f = &snapshotCaller{navigationListeners: []any{map[string]any{"type": "navigate"}}}
	if pageListenersAllowed(f) {
		t.Fatal("a page-world Navigation listener was treated as safe")
	}
	if f.windowContext != nil {
		t.Fatalf("window listeners were read outside the main world: %v", f.windowContext)
	}
	if f.windowExpression != "this" {
		t.Fatalf("window handle used a rebindable expression: %q", f.windowExpression)
	}
	f = &snapshotCaller{windowListeners: []any{map[string]any{"type": "click"}}}
	if pageListenersAllowed(f) {
		t.Fatal("main-world window click listener was treated as safe")
	}
	f = &snapshotCaller{navigationProbeError: true}
	if pageListenersAllowed(f) {
		t.Fatal("a failed Navigation getter was treated as safe")
	}
	f = &snapshotCaller{navigationOverwritten: true}
	if pageListenersAllowed(f) {
		t.Fatal("a page supplied Navigation property was treated as safe")
	}
	for _, tc := range []snapshotCaller{
		{navigationGetter: "function get navigation() { return fake; }"},
		{navigationClass: "EventTarget"},
		{missingPrototype: true},
	} {
		if pageListenersAllowed(&tc) {
			t.Fatal("unproven native Navigation object was treated as safe")
		}
	}
	f = &snapshotCaller{}
	if !pageListenersAllowed(f) {
		t.Fatal("native Navigation without handlers was refused")
	}
	if got := f.params["Runtime.callFunctionOn"]["functionDeclaration"]; got != "function(){ return this.navigation; }" {
		t.Fatalf("Navigation was not read directly through the native accessor: %v", got)
	}
}

// Current Chrome keeps navigation as an own native accessor on the window.
// V8 reports it as a value in the accessor listing; page overrides show up as
// a data property (absent from that listing) or as a non-native getter.
func TestPageListenersOwnNavigationAccessor(t *testing.T) {
	f := &snapshotCaller{navigationOwnNative: true}
	if !pageListenersAllowed(f) {
		t.Fatal("the native own navigation accessor was refused")
	}
	if got := f.params["Runtime.getProperties"]["accessorPropertiesOnly"]; got != true {
		t.Fatalf("window navigation was not read from the accessor listing: %v", got)
	}
	for _, call := range f.calls {
		if call == "Runtime.callFunctionOn" {
			t.Fatal("the native accessor's value was read a second time through page-visible JavaScript")
		}
	}
	f = &snapshotCaller{navigationOwnNative: true, navigationListeners: []any{map[string]any{"type": "navigate"}}}
	if pageListenersAllowed(f) {
		t.Fatal("a navigate listener on the native own Navigation was treated as safe")
	}

	nativeGetter := map[string]any{"type": "function", "className": "Function", "description": "function get navigation() { [native code] }", "objectId": "native-getter"}
	f = &snapshotCaller{navigationOwnGet: nativeGetter}
	if !pageListenersAllowed(f) {
		t.Fatal("an own accessor with the native getter was refused")
	}

	for name, tc := range map[string]snapshotCaller{
		"data property":              {navigationOverwritten: true},
		"page getter":                {navigationOwnGet: map[string]any{"type": "function", "className": "Function", "description": "get(){return fake}", "objectId": "page-getter"}},
		"bound getter":               {navigationOwnGet: map[string]any{"type": "function", "className": "Function", "description": "function () { [native code] }", "objectId": "bound-getter"}},
		"proxy getter":               {navigationOwnGet: map[string]any{"type": "object", "subtype": "proxy", "className": "Function", "description": "Proxy(Function)", "objectId": "proxy-getter"}},
		"native non-object":          {navigationOwnNative: true, navigationClass: "EventTarget"},
		"native getter, fake result": {navigationOwnGet: nativeGetter, navigationClass: "EventTarget"},
	} {
		if pageListenersAllowed(&tc) {
			t.Fatalf("%s: a page override of window.navigation was treated as safe", name)
		}
	}
}

func TestTargetGuardTokenBindsElementDocumentAndFacts(t *testing.T) {
	probe := func(frame, loader string, contextID, identity float64, hash string) string {
		t.Helper()
		f := &snapshotCaller{frame: frame, loader: loader, world: contextID, identity: identity, hash: hash}
		info, err := inspectTargetOn(f, TargetProbe{Kind: "click", Selector: "#go"}, func() error { return nil })
		if err != nil || len(info.GuardToken) != 64 {
			t.Fatalf("probe: %+v %v", info, err)
		}
		return info.GuardToken
	}
	base := probe("frame", "loader", 17, 1, "bound")
	for _, other := range []string{
		probe("frame", "loader", 17, 2, "bound"),
		probe("frame", "loader", 17, 1, "changed"),
		probe("frame", "next-loader", 17, 1, "bound"),
		probe("next-frame", "loader", 17, 1, "bound"),
		probe("frame", "loader", 18, 1, "bound"),
	} {
		if other == base {
			t.Fatal("target guard token ignored an identity, document, or fact change")
		}
	}
}

func TestFormSnapshotContextReuseIsDocumentScoped(t *testing.T) {
	var cache formSnapshotWorld
	probe := func(target, frame, loader string, world float64, wantCreate int, wantID int) {
		t.Helper()
		f := &snapshotCaller{frame: frame, loader: loader, world: world}
		if _, err := inspectTargetCachedOn(f, TargetProbe{}, func() error { return nil }, &cache, target); err != nil {
			t.Fatal(err)
		}
		created := 0
		for _, call := range f.calls {
			if call == "Page.createIsolatedWorld" {
				created++
			}
		}
		if created != wantCreate || f.params["Runtime.evaluate"]["contextId"] != wantID {
			t.Fatalf("context reuse: calls=%v params=%v", f.calls, f.params)
		}
	}
	probe("target", "frame", "loader", 17, 1, 17)
	probe("target", "frame", "loader", 18, 0, 17)
	probe("target", "frame", "next-loader", 19, 1, 19)
	probe("next-target", "frame", "next-loader", 20, 1, 20)
	probe("next-target", "next-frame", "next-loader", 21, 1, 21)
	f := &snapshotCaller{frame: "next-frame", loader: "next-loader", evalError: errors.New("Cannot find context with specified id")}
	if _, err := inspectTargetCachedOn(f, TargetProbe{}, func() error { return nil }, &cache, "next-target"); err == nil {
		t.Fatal("lost context was accepted")
	}
	probe("next-target", "next-frame", "next-loader", 22, 1, 22)
	if _, err := inspectTargetCachedOn(&snapshotCaller{frame: "next-frame", loader: "", world: 23.0}, TargetProbe{}, func() error { return nil }, &cache, "next-target"); !errors.Is(err, ErrTargetChanged) {
		t.Fatalf("missing document loader must refuse a guard token: %v", err)
	}
}

func TestFormSnapshotRefusesEvaluateException(t *testing.T) {
	f := &snapshotCaller{frame: "root", world: 17.0, exception: true}
	if _, err := inspectTargetOn(f, TargetProbe{}, func() error { return nil }); err == nil {
		t.Fatal("exception result accepted")
	}
}

func TestFormSnapshotInspectTargetDriverFence(t *testing.T) {
	for _, phase := range []string{"Page.getFrameTree", "Page.createIsolatedWorld", "Runtime.evaluate"} {
		t.Run(phase, func(t *testing.T) {
			f := startLatencyCDP(t, nil)
			m, id := newBudgetSession(t, f)
			defer m.StopAll()
			f.mu.Lock()
			f.callHook = func(method string, params map[string]any) (map[string]any, bool) {
				if method == phase {
					forceHandoff(m, id)
				}
				switch method {
				case "Page.getFrameTree":
					return map[string]any{"frameTree": map[string]any{"frame": map[string]any{"id": "root", "loaderId": "loader"}}}, true
				case "Page.createIsolatedWorld":
					return map[string]any{"executionContextId": 17.0}, true
				case "Runtime.evaluate":
					return map[string]any{"result": map[string]any{"value": map[string]any{"resolved": true}}}, true
				}
				return nil, false
			}
			f.mu.Unlock()
			if _, err := m.InspectTarget(id, TargetProbe{Kind: "click", Selector: "#submit"}); !errors.Is(err, ErrHandedOff) {
				t.Fatalf("handoff during %s escaped driver fence: %v", phase, err)
			}
		})
	}
}

func TestFormSnapshotRequiresIsolatedWorld(t *testing.T) {
	f := &snapshotCaller{frame: "root", loader: "loader", world: 17.0}
	checks := 0
	info, err := inspectTargetOn(f, TargetProbe{Kind: "click", Selector: "#submit"}, func() error { checks++; return nil })
	if err != nil || !info.Resolved || len(info.GuardToken) != 64 || info.ContentHash != "bound" || len(info.FormFiles) != 1 || info.FormFiles[0].Name != "invoice.txt" {
		t.Fatalf("snapshot: %+v %v", info, err)
	}
	if f.params["Page.createIsolatedWorld"]["frameId"] != "root" || checks != 5 {
		t.Fatalf("missing frame/context/fences: %+v checks=%d", f.params, checks)
	}
	for _, world := range []any{nil, 0.0, -1.0, 1.5, "17"} {
		bad := &snapshotCaller{frame: "root", world: world}
		if _, err := inspectTargetOn(bad, TargetProbe{}, func() error { return nil }); !errors.Is(err, ErrTargetChanged) || bad.params["Runtime.evaluate"] != nil {
			t.Fatalf("invalid world fell back to default: world=%v err=%v", world, err)
		}
	}
}

func TestFormSnapshotStopsOnReadOrFenceFailure(t *testing.T) {
	for _, method := range []string{"Page.getFrameTree", "Page.createIsolatedWorld", "Runtime.evaluate"} {
		f := &snapshotCaller{frame: "root", world: 17.0, fail: method}
		if _, err := inspectTargetOn(f, TargetProbe{}, func() error { return nil }); err == nil {
			t.Fatal("read failure accepted")
		}
		if f.calls[len(f.calls)-1] != method {
			t.Fatalf("continued after failure: %v", f.calls)
		}
	}
	for failAt := 1; failAt <= 4; failAt++ {
		f := &snapshotCaller{frame: "root", world: 17.0}
		n := 0
		_, err := inspectTargetOn(f, TargetProbe{}, func() error {
			n++
			if n == failAt {
				return ErrHandedOff
			}
			return nil
		})
		if !errors.Is(err, ErrHandedOff) || len(f.calls) != failAt-1 {
			t.Fatalf("continued after fence %d: %v %v", failAt, f.calls, err)
		}
	}
}

func TestFormSnapshotForgetsContextOnAnyEvaluateError(t *testing.T) {
	var cache formSnapshotWorld
	ok := &snapshotCaller{frame: "frame", loader: "loader", world: 17.0}
	if _, err := inspectTargetCachedOn(ok, TargetProbe{}, func() error { return nil }, &cache, "target"); err != nil {
		t.Fatal(err)
	}
	bad := &snapshotCaller{frame: "frame", loader: "loader", evalError: errors.New("synthetic evaluate failure")}
	if _, err := inspectTargetCachedOn(bad, TargetProbe{}, func() error { return nil }, &cache, "target"); err == nil {
		t.Fatal("evaluate failure was accepted")
	}
	next := &snapshotCaller{frame: "frame", loader: "loader", world: 18.0}
	if _, err := inspectTargetCachedOn(next, TargetProbe{}, func() error { return nil }, &cache, "target"); err != nil {
		t.Fatal(err)
	}
	created := 0
	for _, call := range next.calls {
		if call == "Page.createIsolatedWorld" {
			created++
		}
	}
	if created != 1 || next.params["Runtime.evaluate"]["contextId"] != 18 {
		t.Fatalf("evaluate failure kept the stale context: calls=%v params=%v", next.calls, next.params)
	}
}
