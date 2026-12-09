package platform

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The pages of the tracked-chooser scenario (citadel-cli#1738 S3): the main
// page opens a file chooser and a popup; the popup page has its own chooser,
// a same-origin iframe whose chooser the scenario clears by navigating the
// iframe, and a cross-origin iframe (served from a second test server) whose
// chooser must be recorded with cross_site.
const trackFramePage = `<!doctype html><title>frame</title>
<input id="h" type="file" style="position:absolute;left:10px;top:10px;width:200px;height:40px">`

const trackFrame2Page = `<!doctype html><title>frame2</title><p>second frame</p>`

const trackPopupPage = `<!doctype html><title>popup</title>
<iframe id="fr" src="/frame" style="position:absolute;left:0;top:0;width:400px;height:200px;border:0"></iframe>
<input id="g" type="file" style="position:absolute;left:0;top:220px">
<button id="swap" style="position:absolute;left:120px;top:260px" onclick="document.getElementById('fr').src='/frame2'">swap</button>
<iframe id="xfr" src="{{XFRAME}}" style="position:absolute;left:0;top:340px;width:400px;height:200px;border:0"></iframe>`

const trackMainPage = `<!doctype html><title>main</title>
<input id="f" type="file" style="position:absolute;left:0;top:0">
<button id="pop" style="position:absolute;left:120px;top:40px" onclick="window.open('/popup','_blank')">popup</button>`

// runTrackedChooserWatcherRealBrowser walks the chooser watcher's transitions
// against a real browser in a tracking (local-mode) session:
//
//  1. a chooser opened on the active page is recorded;
//  2. the popup taking over the active slot clears it;
//  3. a chooser opened on the new active page is recorded on that target,
//     with the next generation id;
//  4. reloading the page clears it;
//  5. a chooser opened inside a same-origin subframe is recorded with its
//     frame's URL, and navigating that frame clears it;
//  6. a chooser opened inside a cross-origin subframe is recorded with
//     cross_site set, so a later attach can refuse it.
//
// The OS-specific tests supply the manager.
func runTrackedChooserWatcherRealBrowser(t *testing.T, m *CobrowseSessionManager) {
	t.Helper()
	// A second server is a different origin from the popup (same loopback
	// site, so Chrome keeps the frame in the same page target).
	xframe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, trackFramePage)
	}))
	t.Cleanup(xframe.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/popup":
			fmt.Fprint(w, strings.ReplaceAll(trackPopupPage, "{{XFRAME}}", xframe.URL+"/xframe"))
		case "/frame":
			fmt.Fprint(w, trackFramePage)
		case "/frame2":
			fmt.Fprint(w, trackFrame2Page)
		default:
			fmt.Fprint(w, trackMainPage)
		}
	}))
	t.Cleanup(srv.Close)
	popupURL := srv.URL + "/popup"

	m.EnableTargetTracking(nil, nil)
	st, err := m.StartSession(srv.URL + "/")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	t.Cleanup(func() { _ = m.Stop(st.ID) })

	waitCond(t, 30*time.Second, "the main page with the file input", func() bool {
		_, err := m.Extract(st.ID, "#f", nil)
		return err == nil
	})

	// 1. A chooser opened on the active page is recorded, keyed by the target.
	if _, err := m.Click(st.ID, "#f", nil, nil); err != nil {
		t.Fatalf("click file input: %v", err)
	}
	var first FileChooserPending
	waitCond(t, 20*time.Second, "the chooser on the main page", func() bool {
		s, ok := m.SessionStatus(st.ID)
		if ok && s.FileChooser != nil {
			first = *s.FileChooser
			return true
		}
		return false
	})
	if first.BackendNodeID <= 0 || first.ChooserID == 0 || first.TargetID == "" {
		t.Fatalf("pending chooser = %+v", first)
	}
	if s, _ := m.SessionStatus(st.ID); first.TargetID != s.ActiveTarget {
		t.Fatalf("chooser target %q is not the active target %q", first.TargetID, s.ActiveTarget)
	}

	// 2. The popup takes over the active slot: the chooser clears.
	if _, err := m.Click(st.ID, "#pop", nil, nil); err != nil {
		t.Fatalf("click popup: %v", err)
	}
	waitCond(t, 20*time.Second, "the popup to become the active target", func() bool {
		s, ok := m.SessionStatus(st.ID)
		return ok && s.ActiveTarget != "" && s.ActiveTarget != first.TargetID
	})
	waitCond(t, 20*time.Second, "the chooser to clear on the target switch", func() bool {
		s, ok := m.SessionStatus(st.ID)
		return ok && s.FileChooser == nil
	})
	second := ""
	if s, ok := m.SessionStatus(st.ID); ok {
		second = s.ActiveTarget
	}

	// 3. A chooser on the new active page is recorded on that target, with the
	// next generation id. The watcher may still be redialing, so retry the
	// click until the chooser shows up.
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := m.Click(st.ID, "#g", nil, nil); err != nil {
			t.Fatalf("click popup file input: %v", err)
		}
		var got FileChooserPending
		found := false
		inner := time.Now().Add(2 * time.Second)
		for time.Now().Before(inner) {
			s, ok := m.SessionStatus(st.ID)
			if ok && s.FileChooser != nil {
				got = *s.FileChooser
				found = true
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if found {
			if got.TargetID != second || got.ChooserID <= first.ChooserID {
				t.Fatalf("popup chooser = %+v (active %q, first generation %d)", got, second, first.ChooserID)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no chooser was recorded on the popup")
		}
	}

	// 4. Reloading the page clears the chooser.
	if _, err := m.Navigate(st.ID, popupURL); err != nil {
		t.Fatalf("navigate popup: %v", err)
	}
	waitCond(t, 20*time.Second, "the chooser to clear on reload", func() bool {
		s, ok := m.SessionStatus(st.ID)
		return ok && s.FileChooser == nil
	})

	// 5. A chooser inside the same-origin subframe is recorded with the
	// frame's URL; navigating that frame clears it. The iframe reloads with
	// the popup, so retry the click until the frame is up.
	x, y := 30.0, 30.0
	deadline = time.Now().Add(30 * time.Second)
	var sub FileChooserPending
	for {
		if _, err := m.Click(st.ID, "", &x, &y); err != nil {
			t.Fatalf("click subframe file input: %v", err)
		}
		found := false
		inner := time.Now().Add(2 * time.Second)
		for time.Now().Before(inner) {
			s, ok := m.SessionStatus(st.ID)
			if ok && s.FileChooser != nil {
				sub = *s.FileChooser
				found = true
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if found && sub.FrameURL != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no chooser was recorded in the subframe")
		}
	}
	if !strings.Contains(sub.FrameURL, "/frame") || sub.CrossSite {
		t.Fatalf("subframe chooser = %+v", sub)
	}
	if _, err := m.Click(st.ID, "#swap", nil, nil); err != nil {
		t.Fatalf("click swap: %v", err)
	}
	waitCond(t, 20*time.Second, "the chooser to clear on the subframe navigation", func() bool {
		s, ok := m.SessionStatus(st.ID)
		return ok && s.FileChooser == nil
	})

	// 6. A chooser inside the cross-origin subframe is recorded with its
	// frame's URL and cross_site set. The frame loads on its own server, so
	// retry the click until it is up.
	x, y = 30.0, 370.0
	deadline = time.Now().Add(30 * time.Second)
	for {
		if _, err := m.Click(st.ID, "", &x, &y); err != nil {
			t.Fatalf("click cross-origin subframe file input: %v", err)
		}
		found := false
		inner := time.Now().Add(2 * time.Second)
		for time.Now().Before(inner) {
			s, ok := m.SessionStatus(st.ID)
			if ok && s.FileChooser != nil {
				sub = *s.FileChooser
				found = true
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if found && sub.FrameURL != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no chooser was recorded in the cross-origin subframe")
		}
	}
	if !strings.Contains(sub.FrameURL, "/xframe") || !sub.CrossSite {
		t.Fatalf("cross-origin subframe chooser = %+v", sub)
	}
}
