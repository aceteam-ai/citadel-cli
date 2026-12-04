package platform

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The browser CI jobs opt in to this fixture on Linux and Windows.
func TestRealBrowserGuardedClickRefusesBeforeMouseEvent(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("native browser fixture runs in browser CI")
	}
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<output id="state">0,0</output><button id="go" onclick="window.clicks++;show()">Open</button>
<a id="safe" href="/next">Read more</a><a id="scripted" href="/next" onclick="return false">Read here</a>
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
	safe, err := m.InspectTarget(st.ID, TargetProbe{Kind: "click", Selector: "#safe"})
	if err != nil || !safe.Resolved || safe.LinkScript || safe.Href != page.URL+"/next" {
		t.Fatalf("plain GET anchor was not classified: %+v %v", safe, err)
	}
	scripted, err := m.InspectTarget(st.ID, TargetProbe{Kind: "click", Selector: "#scripted"})
	if err != nil || !scripted.Resolved || !scripted.LinkScript {
		t.Fatalf("script-handled anchor was classified as plain: %+v %v", scripted, err)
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
}
