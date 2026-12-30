package platform

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Co-browse prefers the Google Chrome stable the user installed
// (citadel-cli#1806). These cases pin that order on every OS's discovery.

func linuxProbe(env map[string]string, onPath []string, execs []string) linuxBrowserProbe {
	path := map[string]bool{}
	for _, n := range onPath {
		path[n] = true
	}
	files := map[string]bool{}
	for _, f := range execs {
		files[f] = true
	}
	return linuxBrowserProbe{
		getenv: func(k string) string { return env[k] },
		isExec: func(p string) bool { return files[p] },
		lookPath: func(n string) (string, error) {
			if path[n] {
				return "/usr/bin/" + n, nil
			}
			return "", errors.New("not found")
		},
	}
}

func TestDiscoverLinuxBrowserOrder(t *testing.T) {
	all := []string{"chrome", "chromium-browser", "chromium", "google-chrome", "google-chrome-stable"}
	cases := []struct {
		name   string
		env    map[string]string
		onPath []string
		execs  []string
		want   string
		kind   string
	}{
		{"chrome stable before everything", nil, all, nil, "google-chrome-stable", "chrome"},
		{"google-chrome before chromium", nil, []string{"chromium", "chromium-browser", "google-chrome"}, nil, "google-chrome", "chrome"},
		{"chromium fallback", nil, []string{"chromium-browser", "chromium"}, nil, "chromium", "chromium"},
		{"chromium-browser fallback", nil, []string{"chromium-browser", "chrome"}, nil, "chromium-browser", "chromium"},
		{"chrome last", nil, []string{"chrome"}, nil, "chrome", "chrome"},
		{"env path wins over chrome", map[string]string{EnvCobrowseBrowser: "/opt/x/chromium"}, all, []string{"/opt/x/chromium"}, "/opt/x/chromium", "chromium"},
		{"env path quoted", map[string]string{EnvCobrowseBrowser: ` "/opt/google/chrome/google-chrome" `}, nil, []string{"/opt/google/chrome/google-chrome"}, "/opt/google/chrome/google-chrome", "chrome"},
		{"env name chromium skips chrome", map[string]string{EnvCobrowseBrowser: "Chromium"}, all, nil, "chromium", "chromium"},
		{"env name chrome", map[string]string{EnvCobrowseBrowser: "chrome"}, []string{"chromium", "google-chrome"}, nil, "google-chrome", "chrome"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			info, err := discoverLinuxBrowser(linuxProbe(c.env, c.onPath, c.execs))
			if err != nil {
				t.Fatal(err)
			}
			if info.Path != c.want || info.Kind != c.kind {
				t.Fatalf("got %+v, want %s (%s)", info, c.want, c.kind)
			}
		})
	}
}

func TestDiscoverLinuxBrowserNeverFallsBackFromOverride(t *testing.T) {
	all := []string{"google-chrome-stable", "chromium"}
	for _, c := range []struct {
		name, val, wantMsg string
		onPath             []string
	}{
		{"missing path", "/opt/none/chrome", "not an existing executable file", all},
		{"unknown name", "firefox", "one of: chrome, chromium", all},
		{"named kind absent", "chrome", "no chrome found", []string{"chromium"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := discoverLinuxBrowser(linuxProbe(map[string]string{EnvCobrowseBrowser: c.val}, c.onPath, nil))
			if !errors.Is(err, ErrNoBrowser) || !strings.Contains(err.Error(), c.wantMsg) {
				t.Fatalf("got %v, want ErrNoBrowser containing %q", err, c.wantMsg)
			}
		})
	}
}

func TestDiscoverLinuxBrowserNoneListsSearched(t *testing.T) {
	_, err := discoverLinuxBrowser(linuxProbe(nil, nil, nil))
	if !errors.Is(err, ErrNoBrowser) {
		t.Fatalf("want ErrNoBrowser, got %v", err)
	}
	for _, n := range linuxBrowserNames {
		if !strings.Contains(err.Error(), "PATH:"+n) {
			t.Errorf("error does not list %s: %v", n, err)
		}
	}
	if !strings.Contains(err.Error(), "google-chrome-stable") || !strings.Contains(err.Error(), EnvCobrowseBrowser) {
		t.Errorf("error should say what to install and how to override: %v", err)
	}
}

// A nil getenv (the meeting bot and render builtins' lookup) ignores the
// co-browse override and keeps the Chrome-first PATH order.
func TestDiscoverLinuxBrowserNilGetenvIgnoresOverride(t *testing.T) {
	p := linuxProbe(map[string]string{EnvCobrowseBrowser: "/opt/none/x"}, []string{"chromium", "google-chrome"}, nil)
	p.getenv = nil
	info, err := discoverLinuxBrowser(p)
	if err != nil || info.Path != "google-chrome" {
		t.Fatalf("got %+v err %v", info, err)
	}
}

// Windows: an installed Chrome wins over Edge wherever Edge is found.
func TestDiscoverWindowsBrowser_ChromeBeforeEveryEdge(t *testing.T) {
	machineChrome := `C:\Program Files\Google\Chrome\Application\chrome.exe`
	edge := `C:\Program Files\Microsoft\Edge\Application\msedge.exe`
	edge86 := `C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`
	appEdge := `D:\Apps\Edge\msedge.exe`
	f := &fakeWinProbe{
		env:    baseWinEnv(),
		files:  map[string]bool{machineChrome: true, edge: true, edge86: true, appEdge: true},
		app:    map[string]string{"HKCU|msedge.exe": appEdge},
		onPath: map[string]string{"msedge.exe": `E:\bin\msedge.exe`},
	}
	info, err := discoverWindowsBrowser(f.probe())
	if err != nil || info.Path != machineChrome || info.Kind != "chrome" {
		t.Fatalf("got %+v err %v, want machine Chrome", info, err)
	}
}

// macOS: an installed Chrome wins over Edge, Chromium and PATH browsers.
func TestDiscoverMacBrowser_ChromeBeforeEveryOther(t *testing.T) {
	chromium := "/Applications/Chromium.app/Contents/MacOS/Chromium"
	files := map[string]bool{macChrome: true, macEdge: true, chromium: true, macCanary: true}
	path := map[string]string{"chromium": "/opt/homebrew/bin/chromium", "microsoft-edge": "/usr/local/bin/microsoft-edge"}
	info, err := discoverMacBrowser(macProbe(files, nil, path))
	if err != nil || info.Path != macChrome || info.Kind != "chrome" {
		t.Fatalf("got %+v err %v, want Google Chrome", info, err)
	}
}

func TestCleanBrowserVersion(t *testing.T) {
	long := "Chrome/" + strings.Repeat("1", maxBrowserVersionLen)
	for in, want := range map[string]string{
		"Chrome/131.0.6778.85":      "Chrome/131.0.6778.85",
		"  HeadlessChrome/131.0.1 ": "HeadlessChrome/131.0.1",
		"Microsoft Edge/131.0.2903": "Microsoft Edge/131.0.2903",
		"":                          "",
		"Chrome":                    "",
		"/131":                      "",
		"Chrome/":                   "",
		"Chrome/1/2":                "",
		"Chrome/131\n<script>":      "",
		"Chrome/131;rm":             "",
		long:                        "",
		"Chr\u00f6me/131.0":         "",
	} {
		if got := cleanBrowserVersion(in); got != want {
			t.Errorf("cleanBrowserVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

func versionServer(t *testing.T, h http.HandlerFunc) int {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	_, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	var p int
	fmt.Sscanf(port, "%d", &p)
	return p
}

func TestBrowserProductVersion(t *testing.T) {
	port := versionServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/json/version" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"Browser": "Chrome/131.0.6778.85", "User-Agent": "x"})
	})
	got, err := browserProductVersion(port)
	if err != nil || got != "Chrome/131.0.6778.85" {
		t.Fatalf("got %q err %v", got, err)
	}

	bad := versionServer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"Browser": "Chrome/1\u0007bell"})
	})
	if v, err := browserProductVersion(bad); err == nil {
		t.Fatalf("unclean value accepted: %q", v)
	}
	if _, err := browserProductVersion(0); err == nil {
		t.Fatal("port 0 must fail")
	}
}

func TestFillBrowserVersion(t *testing.T) {
	port := versionServer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"Browser": "Chrome/131.0.6778.85"})
	})
	p := &cobrowseProc{debugPort: port}
	fillBrowserVersion(p)
	if p.browserVersion != "Chrome/131.0.6778.85" {
		t.Fatalf("version %q", p.browserVersion)
	}
	// A dead endpoint leaves it unknown and does not panic or fail.
	dead := &cobrowseProc{debugPort: 1}
	fillBrowserVersion(dead)
	if dead.browserVersion != "" {
		t.Fatalf("dead endpoint gave %q", dead.browserVersion)
	}
	fillBrowserVersion(nil)
}

// Session status reports the launched browser's kind and version, and omits a
// version that is unknown.
func TestSessionStatusReportsBrowserVersion(t *testing.T) {
	prev := launchCobrowseProc
	t.Cleanup(func() { launchCobrowseProc = prev })
	version := "Chrome/131.0.6778.85"
	launchCobrowseProc = func(string, string, LaunchOptions) (*cobrowseProc, error) {
		return &cobrowseProc{
			debugPort: 9001, display: ":51", browser: "chrome", browserVersion: version,
			browserPID: 100001, exited: make(chan struct{}),
			stop: func() error { return nil },
		}, nil
	}
	m := newCobrowseSessionManager(trustedBaseDir(t), 2)
	st, err := m.StartSession("https://a.example")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Stop(st.ID) })
	if st.Browser != "chrome" || st.BrowserVersion != version {
		t.Fatalf("start status browser=%q version=%q", st.Browser, st.BrowserVersion)
	}
	got, ok := m.SessionStatus(st.ID)
	if !ok {
		t.Fatal("session not found")
	}
	b, _ := json.Marshal(got)
	if !strings.Contains(string(b), `"browser":"chrome"`) || !strings.Contains(string(b), `"browser_version":"`+version+`"`) {
		t.Fatalf("status JSON %s", b)
	}

	version = ""
	st2, err := m.StartSession("https://b.example")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Stop(st2.ID) })
	b, _ = json.Marshal(st2)
	if strings.Contains(string(b), "browser_version") {
		t.Fatalf("unknown version must be omitted: %s", b)
	}
}
