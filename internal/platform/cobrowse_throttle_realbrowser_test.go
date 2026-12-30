package platform

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// runThrottleRealBrowser proves offline fails a navigation (nothing reaches
// the server) and none restores it, across the other connections that open and
// close on the same page in between.
func runThrottleRealBrowser(t *testing.T, m *CobrowseSessionManager) {
	var next atomic.Int64
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/next" {
			next.Add(1)
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<!doctype html><link rel="icon" href="data:,"><span id="ready">%s</span>`, r.URL.Path)
	}))
	defer page.Close()
	st, err := m.StartSession(page.URL + "/first")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Stop(st.ID) }()
	shows := func(path string) func() bool {
		return func() bool {
			got, err := m.ExtractBounded(st.ID, "#ready", nil, 100)
			return err == nil && got.Text == path
		}
	}
	if !waitEffectProbe(20*time.Second, shows("/first")) {
		t.Fatal("start page did not load")
	}

	if st, err = m.SetThrottle(st.ID, "offline"); err != nil || st.Throttle != "offline" {
		t.Fatalf("offline: %q %v", st.Throttle, err)
	}
	for range 2 {
		// The result is not judged by its error: what matters is that the page
		// did not load and the server saw nothing.
		_, _ = m.Navigate(st.ID, page.URL+"/next")
		time.Sleep(500 * time.Millisecond)
		if shows("/next")() || next.Load() != 0 {
			t.Fatalf("navigation succeeded while offline (server saw %d)", next.Load())
		}
	}
	if now, _ := m.SessionStatus(st.ID); now.Throttle != "offline" {
		t.Fatalf("throttle after a navigation = %q", now.Throttle)
	}

	if st, err = m.SetThrottle(st.ID, "slow_3g"); err != nil || st.Throttle != "slow_3g" {
		t.Fatalf("slow_3g: %q %v", st.Throttle, err)
	}
	begin := time.Now()
	_, _ = m.Navigate(st.ID, page.URL+"/next")
	if !waitEffectProbe(30*time.Second, shows("/next")) {
		t.Fatal("page did not load on slow_3g")
	}
	if took := time.Since(begin); took < 1900*time.Millisecond {
		t.Fatalf("slow_3g navigation took only %s", took)
	}

	if st, err = m.SetThrottle(st.ID, "offline"); err != nil {
		t.Fatal(err)
	}
	if st, err = m.SetThrottle(st.ID, ThrottleNone); err != nil || st.Throttle != ThrottleNone {
		t.Fatalf("none: %q %v", st.Throttle, err)
	}
	if _, err := m.Navigate(st.ID, page.URL+"/restored"); err != nil {
		t.Fatal(err)
	}
	if !waitEffectProbe(20*time.Second, shows("/restored")) {
		t.Fatal("none did not restore the network")
	}
}
