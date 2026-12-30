package platform_test

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// Each CI browser job selects one platform-specific name for this fixture.
func TestCobrowseRealBrowserFrameGuard(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Windows browser job uses its own test name")
	}
	runFrameGuardBrowserFixture(t)
}

func TestCobrowseRealBrowserFrameGuardLanding(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Windows browser job uses its own test name")
	}
	runFrameGuardLandingFixture(t)
}

func TestWindowsRealBrowserFrameGuardLanding(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("the Linux browser job uses its own test name")
	}
	runFrameGuardLandingFixture(t)
}

func TestWindowsRealBrowserFrameGuard(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("the Linux browser job uses its own test name")
	}
	runFrameGuardBrowserFixture(t)
}

// runFrameGuardBrowserFixture drives inspect_target and click the way a granted
// caller does: probe the button in the iframe, then click it with the token
// (citadel-cli#2655). The page has a decoy with the same selector outside.
func runFrameGuardBrowserFixture(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("native browser fixture runs in browser CI")
	}
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		button := `<button id="go" onclick="document.querySelector('#state').textContent='clicked'">Next</button><output id="state">waiting</output>`
		if r.URL.Path == "/frame" {
			fmt.Fprint(w, `<div style="height:900px"></div>`+button+`<a id="link" href="/next">Read more</a>`)
			return
		}
		fmt.Fprint(w, button+`<div style="height:1500px"></div><iframe name="questions" src="/frame" style="width:400px;height:250px;margin:30px;border:7px solid"></iframe><iframe name="twin" src="/frame"></iframe>`)
	}))
	defer page.Close()
	m := platform.NewCobrowseSessionManager(filepath.Join(t.TempDir(), "sessions"), 1)
	m.SetLaunchOptions(platform.LaunchOptions{Quiet: true})
	defer m.StopAll()
	h := jobs.NewCobrowseSessionHandlerWithManager(m)
	st, err := m.StartSession(page.URL)
	if err != nil {
		t.Fatal(err)
	}
	text := func(frame string) string {
		fields := map[string]string{"selector": "#state"}
		if frame != "" {
			fields["frame"] = frame
		}
		out, err := dispatch(t, h, "extract", st.ID, fields)
		if err != nil {
			return ""
		}
		s, _ := out["text"].(string)
		return s
	}
	ready := func() {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for text("") != "waiting" || text("questions") != "waiting" || text("twin") != "waiting" {
			if time.Now().After(deadline) {
				t.Fatal("the frames did not load")
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	probe := func(fields map[string]string) map[string]any {
		t.Helper()
		out, err := dispatch(t, h, "inspect_target", st.ID, withField(fields, "kind", "click"))
		if err != nil || out["resolved"] != true {
			t.Fatalf("probe %v: %+v, %v", fields, out, err)
		}
		return out
	}
	click := func(frame, token string) error {
		fields := map[string]string{"selector": "#go", "expected_target_token": token}
		if frame != "" {
			fields["frame"] = frame
		}
		_, err := dispatch(t, h, "click", st.ID, fields)
		return err
	}
	want := func(top, questions, twin string) {
		t.Helper()
		if a, b, c := text(""), text("questions"), text("twin"); a != top || b != questions || c != twin {
			t.Fatalf("top %q, questions %q, twin %q; want %q, %q, %q", a, b, c, top, questions, twin)
		}
	}

	ready()
	info := probe(map[string]string{"selector": "#go", "frame": "questions"})
	if info["page_url"] != page.URL+"/frame" || info["top_url"] != page.URL+"/" {
		t.Fatalf("the probe did not describe the frame: %+v", info)
	}
	token, _ := info["guard_token"].(string)
	// A token is good for its own frame only.
	outer, _ := probe(map[string]string{"selector": "#go"})["guard_token"].(string)
	for _, c := range [][2]string{{"questions", outer}, {"twin", token}, {"", token}, {"questions", ""}} {
		if err := click(c[0], c[1]); !errors.Is(err, platform.ErrTargetChanged) {
			t.Fatalf("frame %q accepted another target's token: %v", c[0], err)
		}
	}
	want("waiting", "waiting", "waiting")
	if err := click("questions", token); err != nil {
		t.Fatalf("a matching token refused the iframe click: %v", err)
	}
	want("waiting", "clicked", "waiting")

	// A frame that loaded a new document invalidates the token.
	if _, err := m.Navigate(st.ID, page.URL+"/?again"); err != nil {
		t.Fatal(err)
	}
	ready()
	if err := click("questions", token); !errors.Is(err, platform.ErrTargetChanged) {
		t.Fatalf("a stale token was accepted: %v", err)
	}
	want("waiting", "waiting", "waiting")

	// A link in a frame is never reported as a safe top-level navigation.
	if link := probe(map[string]string{"selector": "#link", "frame": "questions"}); link["top_level_get"] == true {
		t.Fatalf("frame link: %+v", link)
	}
	if _, err := dispatch(t, h, "inspect_target", st.ID, map[string]string{"kind": "click", "frame": "questions", "x": "1", "y": "1"}); err == nil {
		t.Fatal("coordinates were accepted with a frame")
	}
}

// runFrameGuardLandingFixture checks that a matching token presses the probed
// element or nothing, when the embedding page transforms or covers the iframe.
func runFrameGuardLandingFixture(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("native browser fixture runs in browser CI")
	}
	const overlay = `<div style="position:fixed;inset:0;z-index:9" onclick="document.querySelector('#state').textContent='overlay'"></div>`
	const spoof = `<script>document.elementFromPoint=Document.prototype.elementFromPoint=()=>document.querySelector('iframe')</script>`
	pages := map[string]struct{ style, extra string }{
		"/rotated":     {"transform:rotate(8deg) scale(.9)", ""},
		"/perspective": {"transform:perspective(300px) rotateX(40deg)", ""},
		"/covered":     {"", overlay},
		"/spoofed":     {"", overlay + spoof},
	}
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/frame" {
			fmt.Fprint(w, `<body style="margin:0"><output id="state" style="position:fixed;right:0">waiting</output>`)
			for i := range 12 {
				fmt.Fprintf(w, `<div id="row%d" style="height:20px;width:200px" onclick="document.querySelector('#state').textContent=this.id">Row</div>`, i)
			}
			return
		}
		p := pages[r.URL.Path]
		fmt.Fprintf(w, `<output id="state">waiting</output><br><iframe name="rows" src="/frame" style="width:300px;height:240px;margin:60px;border:0;%s"></iframe>%s`, p.style, p.extra)
	}))
	defer page.Close()
	m := platform.NewCobrowseSessionManager(filepath.Join(t.TempDir(), "sessions"), 1)
	m.SetLaunchOptions(platform.LaunchOptions{Quiet: true})
	defer m.StopAll()
	h := jobs.NewCobrowseSessionHandlerWithManager(m)
	st, err := m.StartSession(page.URL + "/rotated")
	if err != nil {
		t.Fatal(err)
	}
	state := func(frame string) string {
		fields := map[string]string{"selector": "#state"}
		if frame != "" {
			fields["frame"] = frame
		}
		out, err := dispatch(t, h, "extract", st.ID, fields)
		if err != nil {
			return ""
		}
		s, _ := out["text"].(string)
		return s
	}
	for _, c := range []struct {
		path string
		ok   bool
	}{{"/rotated", true}, {"/perspective", false}, {"/covered", false}, {"/spoofed", false}} {
		for _, row := range []string{"row1", "row5", "row9"} {
			if _, err := m.Navigate(st.ID, page.URL+c.path+"?"+row); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(30 * time.Second)
			for state("") != "waiting" || state("rows") != "waiting" {
				if time.Now().After(deadline) {
					t.Fatalf("%s did not load", c.path)
				}
				time.Sleep(200 * time.Millisecond)
			}
			info, err := dispatch(t, h, "inspect_target", st.ID, map[string]string{"kind": "click", "frame": "rows", "selector": "#" + row})
			if err != nil || info["resolved"] != true {
				t.Fatalf("%s %s probe: %+v, %v", c.path, row, info, err)
			}
			token, _ := info["guard_token"].(string)
			fields := map[string]string{"frame": "rows", "selector": "#" + row, "expected_target_token": token}
			_, err = dispatch(t, h, "click", st.ID, fields)
			// A loaded machine can drop input just after a navigation. Only a
			// click that pressed nothing at all is sent again.
			for i := 0; c.ok && err == nil && i < 3 && state("") == "waiting" && state("rows") == "waiting"; i++ {
				time.Sleep(300 * time.Millisecond)
				_, err = dispatch(t, h, "click", st.ID, fields)
			}
			want := "waiting"
			if c.ok {
				want = row
			}
			if c.ok && err != nil || !c.ok && !errors.Is(err, platform.ErrTargetChanged) {
				t.Errorf("%s %s click: %v", c.path, row, err)
			}
			if top, frame := state(""), state("rows"); top != "waiting" || frame != want {
				t.Errorf("%s %s: top %q, frame %q; want %q, %q", c.path, row, top, frame, "waiting", want)
			}
		}
	}
}
