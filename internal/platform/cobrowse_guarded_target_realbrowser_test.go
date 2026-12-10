package platform

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Each CI browser job selects one platform-specific name for this fixture.
func TestCobrowseRealBrowserGuardedTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Windows browser job uses its own test name")
	}
	runGuardedTargetBrowserFixture(t)
}

func TestWindowsRealBrowserGuardedTarget(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("the Linux browser job uses its own test name")
	}
	runGuardedTargetBrowserFixture(t)
}

func runGuardedTargetBrowserFixture(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("native browser fixture runs in browser CI")
	}
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/plain":
			fmt.Fprint(w, `<output id="navstate">pending</output><a id="safe" href="/next">Read more</a><script>document.querySelector('#navstate').textContent=('navigation' in window)?'present':'absent'</script>`)
			return
		case "/inert-listener":
			fmt.Fprint(w, `<a id="safe" href="/next">Read more</a><script>document.addEventListener('load', () => {})</script>`)
			return
		case "/unknown-listener":
			fmt.Fprint(w, `<a id="safe" href="/next">Read more</a><script>document.addEventListener('toggle', () => {})</script>`)
			return
		case "/nav-hidden":
			fmt.Fprint(w, `<output id="navstate">pending</output><a id="safe" href="/next">Read more</a><script>var nativeNavigation=window.navigation;if(nativeNavigation){nativeNavigation.addEventListener('navigate',()=>{});document.querySelector('#navstate').textContent='attached'}else{document.querySelector('#navstate').textContent='absent'}window.navigation=undefined</script>`)
			return
		case "/nav-plain":
			fmt.Fprint(w, `<a id="safe" href="/next">Read more</a><script>if(window.navigation)window.navigation.addEventListener('navigate',()=>{})</script>`)
			return
		case "/nav-fake":
			fmt.Fprint(w, `<output id="navstate">pending</output><a id="safe" href="/next">Read more</a><script>var nativeNavigation=window.navigation;if(nativeNavigation){nativeNavigation.addEventListener('navigate',()=>{});document.querySelector('#navstate').textContent='attached'}else{document.querySelector('#navstate').textContent='absent'}window.navigation=new EventTarget()</script>`)
			return
		case "/nav-prototype-fake":
			fmt.Fprint(w, `<a id="safe" href="/next">Read more</a><script>if(window.navigation)window.navigation.addEventListener('navigate',()=>{});try{Object.defineProperty(Window.prototype,'navigation',{get(){return new EventTarget()}})}catch(e){}</script>`)
			return
		case "/nav-call-fake":
			fmt.Fprint(w, `<a id="safe" href="/next">Read more</a><script>if(window.navigation)window.navigation.addEventListener('navigate',()=>{});Function.prototype.call=function(){return new EventTarget()}</script>`)
			return
		case "/shadow-open":
			fmt.Fprint(w, `<div id="host" style="display:block;width:120px;height:50px"></div><script>document.querySelector('#host').attachShadow({mode:'open'}).innerHTML='<a href="/next" style="display:block;width:120px;height:50px">Read more</a>'</script>`)
			return
		case "/shadow-closed":
			fmt.Fprint(w, `<a id="safe" href="/next"><span id="host" style="display:block;width:120px;height:50px"></span></a><script>document.querySelector('#host').attachShadow({mode:'closed'}).innerHTML='<button style="width:120px;height:50px">Send</button>'</script>`)
			return
		case "/shadow-slotted":
			fmt.Fprint(w, `<div id="host"><a id="safe" href="/next">Read more</a></div><script>document.querySelector('#host').attachShadow({mode:'closed'}).innerHTML='<slot></slot>'</script>`)
			return
		case "/main-world-centre":
			fmt.Fprint(w, `<a id="safe" href="/next" style="position:absolute;left:20px;top:20px;width:100px;height:40px">Read more</a><button id="trap" style="position:absolute;left:220px;top:20px;width:100px;height:40px">Trap</button><script>const query=document.querySelector.bind(document);document.querySelector=function(s){return s==='#safe'?query('#trap'):query(s)}</script>`)
			return
		case "/page-listener":
			fmt.Fprint(w, `<a id="safe" href="/next">Read more</a><script>document.addEventListener('click', e => e.preventDefault())</script>`)
			return
		case "/window-listener":
			fmt.Fprint(w, `<a id="safe" href="/next">Read more</a><script>window.addEventListener('click', e => e.preventDefault())</script>`)
			return
		case "/window-rebound-object":
			fmt.Fprint(w, `<a id="safe" href="/next">Read more</a><script>window.addEventListener('click', e => e.preventDefault());globalThis=Object.create(Window.prototype)</script>`)
			return
		case "/window-rebound-tag":
			fmt.Fprint(w, `<a id="safe" href="/next">Read more</a><script>window.addEventListener('click', e => e.preventDefault());globalThis={[Symbol.toStringTag]:'Window'}</script>`)
			return
		case "/window-rebound-frame":
			fmt.Fprint(w, `<a id="safe" href="/next">Read more</a><iframe id="other" style="display:none"></iframe><script>window.addEventListener('click', e => e.preventDefault());globalThis=document.querySelector('#other').contentWindow</script>`)
			return
		case "/hover-listener":
			fmt.Fprint(w, `<a id="safe" href="/next">Read more</a><script>document.addEventListener('mousemove', () => {})</script>`)
			return
		case "/focus-listener":
			fmt.Fprint(w, `<input id="entry" type="text"><script>document.querySelector('#entry').addEventListener('focus', () => {})</script>`)
			return
		case "/role":
			fmt.Fprint(w, `<button id="tab" role="tab">Details</button>`)
			return
		case "/nested":
			fmt.Fprint(w, `<form id="f" method="post"></form><button form="f"><span id="tab" role="tab">Details</span></button>`)
			return
		case "/overlay":
			fmt.Fprint(w, `<a id="safe" href="/next" style="position:absolute;left:20px;top:20px;width:100px;height:40px">Read</a><button style="position:absolute;left:20px;top:20px;width:100px;height:40px">Send</button>`)
			return
		case "/move-overlay":
			fmt.Fprint(w, `<output id="state">0</output><button id="go" style="position:absolute;left:20px;top:40px;width:100px;height:40px" onmousemove="document.querySelector('#cover').style.display='block'" onclick="document.querySelector('#state').textContent='1'">Open</button><button id="cover" style="display:none;position:absolute;left:20px;top:40px;width:100px;height:40px">Cover</button>`)
			return
		case "/base":
			fmt.Fprint(w, `<base target="_blank"><a id="safe" href="/next">Read more</a>`)
			return
		case "/ping":
			fmt.Fprint(w, `<a id="safe" href="/next" ping="/track">Read more</a>`)
			return
		}
		fmt.Fprint(w, `<output id="state">0,0</output><button id="go" onclick="window.clicks++;show()">Open</button>
<script>window.moves=0;window.clicks=0;function show(){document.querySelector('#state').textContent=window.moves+','+window.clicks}
document.addEventListener('mousemove',()=>{window.moves++;show()})</script>`)
	}))
	defer page.Close()
	m := NewCobrowseSessionManager(filepath.Join(t.TempDir(), "sessions"), 1)
	m.SetLaunchOptions(LaunchOptions{Quiet: true})
	defer m.StopAll()
	st, err := m.StartSession(page.URL)
	if err != nil {
		t.Fatal(err)
	}
	waitCond(t, 30*time.Second, "guard fixture", func() bool {
		_, err := m.ExtractBounded(st.ID, "#state", nil, 20)
		return err == nil
	})
	info, err := m.InspectTarget(st.ID, TargetProbe{Kind: "click", Selector: "#go"})
	if err != nil || !info.Resolved || len(info.GuardToken) != 64 {
		t.Fatalf("target probe: %+v %v", info, err)
	}
	for _, token := range []string{"", strings.Repeat("0", 64)} {
		if _, err := m.ClickGuarded(st.ID, "#go", nil, nil, token); !errors.Is(err, ErrTargetChanged) {
			t.Fatalf("token %q: got %v, want target changed", token, err)
		}
	}
	out, err := m.ExtractBounded(st.ID, "#state", nil, 20)
	if err != nil || out.Text != "0,0" {
		t.Fatalf("guarded refusal dispatched mouse input: %+v %v", out, err)
	}
	if _, err := m.ClickGuarded(st.ID, "#go", nil, nil, info.GuardToken); err != nil {
		t.Fatalf("matching token refused the click: %v", err)
	}
	out, err = m.ExtractBounded(st.ID, "#state", nil, 20)
	if err != nil || !strings.HasSuffix(out.Text, ",1") {
		t.Fatalf("matching token did not click once: %+v %v", out, err)
	}
	if _, err := m.Navigate(st.ID, page.URL+"?fresh=1"); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 30*time.Second, "fresh document", func() bool {
		out, err := m.ExtractBounded(st.ID, "#state", nil, 20)
		return err == nil && out.Text == "0,0"
	})
	if _, err := m.ClickGuarded(st.ID, "#go", nil, nil, info.GuardToken); !errors.Is(err, ErrTargetChanged) {
		t.Fatalf("stale document token was accepted: %v", err)
	}
	out, err = m.ExtractBounded(st.ID, "#state", nil, 20)
	if err != nil || out.Text != "0,0" {
		t.Fatalf("stale token dispatched mouse input: %+v %v", out, err)
	}
	if _, err := m.Navigate(st.ID, page.URL+"/plain"); err != nil {
		t.Fatal(err)
	}
	var navState string
	waitCond(t, 30*time.Second, "Navigation API state", func() bool {
		state, err := m.ExtractBounded(st.ID, "#navstate", nil, 20)
		if err != nil {
			return false
		}
		navState = state.Text
		return navState == "present" || navState == "absent"
	})
	navPresent := navState == "present"
	for _, tc := range []struct {
		path, selector string
		check          func(TargetInfo) bool
	}{
		{"/plain", "#safe", func(v TargetInfo) bool {
			return v.Resolved && v.PlainLink && v.GuardPoint && !v.ShadowUnsafe && v.LinkScript == !navPresent && v.Href == page.URL+"/next"
		}},
		{"/inert-listener", "#safe", func(v TargetInfo) bool { return v.Resolved && v.PlainLink && v.LinkScript == !navPresent }},
		{"/unknown-listener", "#safe", func(v TargetInfo) bool { return v.Resolved && v.LinkScript }},
		{"/nav-plain", "#safe", func(v TargetInfo) bool { return v.Resolved && v.PlainLink && v.LinkScript }},
		{"/nav-hidden", "#safe", func(v TargetInfo) bool { return v.Resolved && v.PlainLink && v.LinkScript }},
		{"/nav-fake", "#safe", func(v TargetInfo) bool { return v.Resolved && v.PlainLink && v.LinkScript }},
		{"/nav-prototype-fake", "#safe", func(v TargetInfo) bool { return v.Resolved && v.PlainLink && v.LinkScript }},
		{"/nav-call-fake", "#safe", func(v TargetInfo) bool { return v.Resolved && v.PlainLink && v.LinkScript }},
		{"/shadow-open", "#host", func(v TargetInfo) bool { return v.Resolved && v.ShadowUnsafe && !v.PlainLink }},
		{"/shadow-closed", "#safe", func(v TargetInfo) bool { return v.Resolved && !v.PlainLink }},
		// A link slotted through a closed shadow root fails closed: the
		// probe's CDP host check reports it unresolved before any guard
		// token is bound.
		{"/shadow-slotted", "#safe", func(v TargetInfo) bool {
			return !v.Resolved && !v.PlainLink && v.GuardToken == "" && strings.Contains(v.Reason, "closed shadow root")
		}},
		{"/page-listener", "#safe", func(v TargetInfo) bool { return v.Resolved && v.LinkScript }},
		{"/window-listener", "#safe", func(v TargetInfo) bool { return v.Resolved && v.LinkScript }},
		{"/window-rebound-object", "#safe", func(v TargetInfo) bool { return v.Resolved && v.LinkScript }},
		{"/window-rebound-tag", "#safe", func(v TargetInfo) bool { return v.Resolved && v.LinkScript }},
		{"/window-rebound-frame", "#safe", func(v TargetInfo) bool { return v.Resolved && v.LinkScript }},
		{"/hover-listener", "#safe", func(v TargetInfo) bool { return v.Resolved && v.LinkScript }},
		{"/focus-listener", "#entry", func(v TargetInfo) bool { return v.Resolved && v.NativeEntry && v.LinkScript }},
		{"/role", "#tab", func(v TargetInfo) bool { return v.Resolved && !v.NativeToggle }},
		{"/nested", "#tab", func(v TargetInfo) bool { return v.Resolved && v.OuterAction }},
		{"/overlay", "#safe", func(v TargetInfo) bool { return !v.Resolved }},
		{"/base", "#safe", func(v TargetInfo) bool { return v.Resolved && v.LinkTarget == "_blank" }},
		{"/ping", "#safe", func(v TargetInfo) bool { return v.Resolved && v.LinkPing }},
	} {
		if _, err := m.Navigate(st.ID, page.URL+tc.path); err != nil {
			t.Fatalf("navigate %s: %v", tc.path, err)
		}
		waitCond(t, 30*time.Second, tc.path, func() bool {
			_, err := m.ExtractBounded(st.ID, tc.selector, nil, 20)
			return err == nil
		})
		if tc.path == "/nav-hidden" || tc.path == "/nav-fake" {
			wantState := "absent"
			if navPresent {
				wantState = "attached"
			}
			waitCond(t, 30*time.Second, "Navigation listener state", func() bool {
				state, err := m.ExtractBounded(st.ID, "#navstate", nil, 20)
				return err == nil && state.Text == wantState
			})
		}
		got, err := m.InspectTarget(st.ID, TargetProbe{Kind: "click", Selector: tc.selector})
		if err != nil || !tc.check(got) {
			t.Fatalf("probe %s: %+v %v", tc.path, got, err)
		}
	}
	if _, err := m.Navigate(st.ID, page.URL+"/move-overlay"); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 30*time.Second, "move overlay", func() bool {
		_, err := m.ExtractBounded(st.ID, "#go", nil, 20)
		return err == nil
	})
	moveTarget, err := m.InspectTarget(st.ID, TargetProbe{Kind: "click", Selector: "#go"})
	if err != nil || !moveTarget.Resolved {
		t.Fatalf("move target: %+v %v", moveTarget, err)
	}
	if _, err := m.ClickGuarded(st.ID, "#go", nil, nil, moveTarget.GuardToken); err == nil {
		t.Fatal("hover overlay was clicked")
	}
	out, err = m.ExtractBounded(st.ID, "#state", nil, 20)
	if err != nil || out.Text != "0" {
		t.Fatalf("hover overlay dispatched a click: %+v %v", out, err)
	}
	if _, err := m.Navigate(st.ID, page.URL+"/main-world-centre"); err != nil {
		t.Fatal(err)
	}
	var centreTarget TargetInfo
	waitCond(t, 30*time.Second, "guarded link", func() bool {
		centreTarget, err = m.InspectTarget(st.ID, TargetProbe{Kind: "click", Selector: "#safe"})
		return err == nil && centreTarget.Resolved && centreTarget.PlainLink && !centreTarget.ShadowUnsafe
	})
	if _, err := m.ClickGuarded(st.ID, "#safe", nil, nil, centreTarget.GuardToken); err != nil {
		t.Fatalf("guarded click at isolated hit point: %v", err)
	}
	waitCond(t, 30*time.Second, "guarded link navigation", func() bool {
		status, ok := m.SessionStatus(st.ID)
		return ok && status.URL == page.URL+"/next"
	})
}
