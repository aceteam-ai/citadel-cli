package platform

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// siteFencePage reports every input it receives to /event. Once armed, the next
// read of document.activeElement (which every action's own probe does) starts a
// redirect to the other site and holds the page until that site was served, so
// the redirect always lands between the start of the action and its input.
const siteFencePage = `<!doctype html><title>fence</title><body style="height:5000px">
<input id="i" autofocus><select id="s"><option value="a">A</option><option value="v">V</option></select>
<script>
for (const kind of ["keydown", "input", "change", "wheel"])
  addEventListener(kind, () => navigator.sendBeacon("/event?host=" + location.hostname + "&kind=" + kind), true);
const native = Object.getOwnPropertyDescriptor(Document.prototype, "activeElement").get;
Object.defineProperty(document, "activeElement", {get() {
  if (window.armed) {
    window.armed = false;
    location.href = %q;
    const hold = new XMLHttpRequest();
    hold.open("GET", "/hold", false);
    try { hold.send(); } catch (e) {}
  }
  return native.call(document);
}});
</script>`

// runSiteFenceRealBrowser is the real-browser acceptance for expected_site
// (citadel-cli#2655). 127.0.0.1 and localhost are two sites on one server.
func runSiteFenceRealBrowser(t *testing.T, m *CobrowseSessionManager) {
	t.Helper()
	var mu sync.Mutex
	events := map[string]int{}
	served := make(chan struct{}, 16)
	var other string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/event":
			mu.Lock()
			events[r.URL.Query().Get("host")]++
			mu.Unlock()
		case "/hold":
			select {
			case <-served:
			case <-time.After(5 * time.Second):
			}
			time.Sleep(300 * time.Millisecond)
		case "/form", "/other":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprintf(w, siteFencePage, other)
			if r.URL.Path == "/other" {
				served <- struct{}{}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	other = strings.Replace(srv.URL, "127.0.0.1", "localhost", 1) + "/other"
	const site, otherSite = "http://127.0.0.1", "http://localhost"
	count := func(host string) int { mu.Lock(); defer mu.Unlock(); return events[host] }

	st, err := m.StartSession(srv.URL + "/form")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	t.Cleanup(func() { _ = m.StopAll() })
	if st.WriteSiteFence != WriteSiteFenceV1 {
		t.Fatalf("status write_site_fence = %q", st.WriteSiteFence)
	}
	s, err := m.sessionForAction(st.ID)
	if err != nil {
		t.Fatal(err)
	}
	eval := func(expr string) any {
		p, err := s.pinAction()
		if err != nil {
			t.Fatal(err)
		}
		v, _ := runtimeEvaluate(p, expr)
		return v
	}
	// A click, not element.focus(): key events need the page itself focused.
	focus := func() {
		t.Helper()
		if _, err := m.Click(st.ID, "#i", nil, nil); err != nil {
			t.Fatalf("focus the field: %v", err)
		}
	}
	open := func(u string) {
		t.Helper()
		if _, err := m.Navigate(st.ID, u); err != nil {
			t.Fatalf("navigate: %v", err)
		}
		waitCond(t, 30*time.Second, "the page", func() bool {
			return eval(`location.href + (document.readyState === "complete" && !!document.querySelector("#s"))`) == u+"true"
		})
		focus()
	}

	for _, a := range siteActions {
		t.Run(a.name, func(t *testing.T) {
			// Control: on the approved site the input arrives.
			open(srv.URL + "/form")
			if strings.HasPrefix(a.name, "type") {
				eval(`document.querySelector("#i").value = "old", true`)
			}
			before := count("127.0.0.1")
			if err := a.run(m, st.ID, site); err != nil {
				t.Fatalf("on the approved site: %v", err)
			}
			waitCond(t, 10*time.Second, "the input on the approved site", func() bool { return count("127.0.0.1") > before })

			// The redirect lands inside the action.
			open(srv.URL + "/form")
			for len(served) > 0 {
				<-served
			}
			if a.name == "select" {
				// Select runs no page code before its input, so the page
				// redirects right after the caller looked at it instead.
				eval(fmt.Sprintf(`location.href = %q, true`, other))
				waitCond(t, 30*time.Second, "the redirect", func() bool { return eval(`location.href`) == other })
			} else {
				eval(`window.armed = true`)
			}
			before, beforeOther := count("127.0.0.1"), count("localhost")
			if err := a.run(m, st.ID, site); err != ErrTargetChanged {
				t.Fatalf("redirected action: err = %v, want ErrTargetChanged", err)
			}
			waitCond(t, 30*time.Second, "the other site", func() bool { return eval(`location.href`) == other })
			time.Sleep(500 * time.Millisecond)
			if n := count("localhost") - beforeOther; n != 0 {
				t.Fatalf("%d input events reached the other site", n)
			}
			if n := count("127.0.0.1") - before; n != 0 {
				t.Fatalf("%d input events were sent", n)
			}

			// Control: the other page does report input it receives.
			focus()
			eval(`document.querySelector("#i").value = "old", true`)
			if err := a.run(m, st.ID, otherSite); err != nil {
				t.Fatalf("on the other site with its own key: %v", err)
			}
			waitCond(t, 10*time.Second, "the input on the other site", func() bool { return count("localhost") > beforeOther })
		})
	}
}
