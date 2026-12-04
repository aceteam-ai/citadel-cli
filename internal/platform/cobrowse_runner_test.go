package platform

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// TestBuildChromeArgs_LinuxArgsUnchanged pins the exact headed (Xvfb) argument
// list (the real runner argv, including --password-store=basic) so the Windows
// headless options cannot change the Linux launch.
func TestBuildChromeArgs_LinuxArgsUnchanged(t *testing.T) {
	t.Setenv(EnvCobrowseUserAgent, "")
	t.Setenv(EnvCobrowseStealth, "")
	got := buildXvfbChromeArgs(9333, "/p", "http://example.test/", LaunchOptions{})
	want := []string{
		"--remote-debugging-port=9333",
		"--remote-debugging-address=127.0.0.1",
		"--user-data-dir=/p",
		"--no-first-run",
		"--no-default-browser-check",
		"--allow-browser-signin=false",
		"--disable-sync",
		"--start-maximized",
		"--disable-blink-features=AutomationControlled",
		"--lang=en-US",
		"--disable-features=Translate",
		"--disable-gpu",
		"--password-store=basic",
		"--",
		"http://example.test/",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("headed args changed:\n got %v\nwant %v", got, want)
	}
}

func TestBuildChromeArgs_NodeWideGuardedArgs(t *testing.T) {
	t.Setenv(EnvCobrowseStealth, "")
	args := buildXvfbChromeArgs(9333, "/p", "http://example.test/", LaunchOptions{DisableNavigationAPI: true})
	if !containsArg(args, "--disable-blink-features=NavigationApi,AutomationControlled") {
		t.Fatalf("node-wide guarded launch lost NavigationApi disable flag: %v", args)
	}
}

func TestBuildChromeArgs_Headless(t *testing.T) {
	args := buildChromeArgs(cobrowseLaunchOptions{
		debugPort:  9444,
		profileDir: `C:\s\cb-1`,
		stealth:    true,
		headless:   true,
		windowSize: "1280,720",
	})
	for _, want := range []string{
		"--headless=new",
		"--window-size=1280,720",
		"--remote-debugging-address=127.0.0.1",
		"--disable-blink-features=AutomationControlled",
	} {
		if !containsArg(args, want) {
			t.Errorf("missing %s in %v", want, args)
		}
	}
	if containsArg(args, "--start-maximized") {
		t.Errorf("headless launch must not request a maximized window: %v", args)
	}
	for _, a := range args {
		if strings.HasPrefix(a, "--remote-allow-origins") {
			t.Errorf("must never allow web origins on the debug socket: %v", args)
		}
	}
}

type fakeWinProbe struct {
	env     map[string]string
	files   map[string]bool
	app     map[string]string // "HKCU|chrome.exe" -> path
	onPath  map[string]string
	lookups []string
}

func (f *fakeWinProbe) probe() windowsBrowserProbe {
	return windowsBrowserProbe{
		getenv: func(k string) string { return f.env[k] },
		isFile: func(p string) bool { return f.files[p] },
		appPath: func(hive, exe string) string {
			return f.app[hive+"|"+exe]
		},
		lookPath: func(name string) (string, error) {
			f.lookups = append(f.lookups, name)
			if p, ok := f.onPath[name]; ok {
				return p, nil
			}
			return "", errors.New("not found")
		},
	}
}

func baseWinEnv() map[string]string {
	return map[string]string{
		"LOCALAPPDATA":      `C:\Users\u\AppData\Local`,
		"ProgramFiles":      `C:\Program Files`,
		"ProgramFiles(x86)": `C:\Program Files (x86)`,
	}
}

func TestDiscoverWindowsBrowser_Order(t *testing.T) {
	userChrome := `C:\Users\u\AppData\Local\Google\Chrome\Application\chrome.exe`
	machineChrome := `C:\Program Files\Google\Chrome\Application\chrome.exe`
	machineChrome86 := `C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`
	appPathChrome := `D:\Apps\Chrome\chrome.exe`
	appPathEdge := `D:\Apps\Edge\msedge.exe`
	edge86 := `C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`
	edge := `C:\Program Files\Microsoft\Edge\Application\msedge.exe`

	cases := []struct {
		name     string
		files    []string
		app      map[string]string
		onPath   map[string]string
		wantPath string
		wantKind string
	}{
		{"per-user chrome first", []string{userChrome, machineChrome, edge86}, nil, nil, userChrome, "chrome"},
		{"machine chrome", []string{machineChrome, edge86}, nil, nil, machineChrome, "chrome"},
		{"machine chrome x86", []string{machineChrome86, edge86}, nil, nil, machineChrome86, "chrome"},
		{"app paths chrome before edge dir", []string{appPathChrome, edge86},
			map[string]string{"HKLM|chrome.exe": `"` + appPathChrome + `"`}, nil, appPathChrome, "chrome"},
		{"app paths HKCU before HKLM", []string{appPathEdge, appPathChrome},
			map[string]string{"HKCU|msedge.exe": appPathEdge, "HKLM|msedge.exe": appPathChrome}, nil, appPathEdge, "edge"},
		{"edge x86 install", []string{edge86, edge}, nil, nil, edge86, "edge"},
		{"edge program files", []string{edge}, nil, nil, edge, "edge"},
		{"PATH last", nil, nil, map[string]string{"msedge.exe": `E:\bin\msedge.exe`}, `E:\bin\msedge.exe`, "edge"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeWinProbe{env: baseWinEnv(), files: map[string]bool{}, app: tc.app, onPath: tc.onPath}
			for _, p := range tc.files {
				f.files[p] = true
			}
			info, err := discoverWindowsBrowser(f.probe())
			if err != nil {
				t.Fatalf("discover: %v", err)
			}
			if info.Path != tc.wantPath || info.Kind != tc.wantKind {
				t.Fatalf("got %+v, want path=%s kind=%s", info, tc.wantPath, tc.wantKind)
			}
		})
	}
}

func TestDiscoverWindowsBrowser_OverrideIsExact(t *testing.T) {
	edge := `C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`
	f := &fakeWinProbe{env: baseWinEnv(), files: map[string]bool{edge: true}}
	f.env[EnvCobrowseBrowser] = `C:\custom\chrome.exe`
	_, err := discoverWindowsBrowser(f.probe())
	if !errors.Is(err, ErrNoBrowser) {
		t.Fatalf("missing override must fail, not fall back to Edge; got %v", err)
	}
	f.files[`C:\custom\chrome.exe`] = true
	info, err := discoverWindowsBrowser(f.probe())
	if err != nil || info.Path != `C:\custom\chrome.exe` || info.Kind != "chrome" {
		t.Fatalf("override: got %+v err %v", info, err)
	}
}

func TestDiscoverWindowsBrowser_OverrideByName(t *testing.T) {
	chrome := `C:\Program Files\Google\Chrome\Application\chrome.exe`
	edge := `C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`
	for _, tc := range []struct{ val, want, kind string }{
		{"edge", edge, "edge"},
		{"EDGE", edge, "edge"},
		{"Chrome", chrome, "chrome"},
	} {
		f := &fakeWinProbe{env: baseWinEnv(), files: map[string]bool{chrome: true, edge: true}}
		f.env[EnvCobrowseBrowser] = tc.val
		info, err := discoverWindowsBrowser(f.probe())
		if err != nil || info.Path != tc.want || info.Kind != tc.kind {
			t.Fatalf("%q: got %+v err %v", tc.val, info, err)
		}
	}
	// A named browser that is not installed never falls back to the other.
	f := &fakeWinProbe{env: baseWinEnv(), files: map[string]bool{chrome: true}}
	f.env[EnvCobrowseBrowser] = "edge"
	if _, err := discoverWindowsBrowser(f.probe()); !errors.Is(err, ErrNoBrowser) {
		t.Fatalf("missing edge must fail, got %v", err)
	}
}

func TestDiscoverWindowsBrowser_OverrideUnknownListsForms(t *testing.T) {
	f := &fakeWinProbe{env: baseWinEnv(), files: map[string]bool{}}
	f.env[EnvCobrowseBrowser] = "firefox"
	_, err := discoverWindowsBrowser(f.probe())
	if !errors.Is(err, ErrNoBrowser) || !strings.Contains(err.Error(), "a path to the browser executable, or one of: chrome, edge") {
		t.Fatalf("got %v", err)
	}
}

func TestDiscoverWindowsBrowser_NoneListsSearched(t *testing.T) {
	f := &fakeWinProbe{env: baseWinEnv(), files: map[string]bool{}}
	_, err := discoverWindowsBrowser(f.probe())
	if !errors.Is(err, ErrNoBrowser) {
		t.Fatalf("want ErrNoBrowser, got %v", err)
	}
	msg := err.Error()
	for _, want := range []string{"Install Microsoft Edge or Google Chrome", `Microsoft\Edge\Application\msedge.exe`, "PATH:chrome.exe", EnvCobrowseBrowser} {
		if !strings.Contains(msg, want) {
			t.Errorf("error should mention %q: %s", want, msg)
		}
	}
}

func TestBrowserKindForPath(t *testing.T) {
	for in, want := range map[string]string{
		`C:\x\MSEDGE.EXE`:              "edge",
		`C:\x\chrome.exe`:              "chrome",
		"/usr/bin/google-chrome":       "chrome",
		"chromium-browser":             "chromium",
		"/opt/thing/chromium":          "chromium",
		`C:\Program Files\x\brave.exe`: "chromium",
	} {
		if got := browserKindForPath(in); got != want {
			t.Errorf("%s: got %s want %s", in, got, want)
		}
	}
}

func TestSessionPidfile_OwnerStartLine(t *testing.T) {
	dir := t.TempDir()
	writeSessionPidfile(dir, 1, 2, 3, 0)
	data, _ := os.ReadFile(filepath.Join(dir, sessionPidfileName))
	if string(data) != "1\n2\n3\n" {
		t.Fatalf("zero owner start must keep the three-line format, got %q", data)
	}
	if got := readSessionOwnerStart(dir); got != 0 {
		t.Fatalf("absent owner start: got %d", got)
	}
	writeSessionPidfile(dir, 1, 2, 0, 133456789012345678)
	if o, b, x := readSessionPidfile(dir); o != 1 || b != 2 || x != 0 {
		t.Fatalf("pids: %d %d %d", o, b, x)
	}
	if got := readSessionOwnerStart(dir); got != 133456789012345678 {
		t.Fatalf("owner start: got %d", got)
	}
}

// TestSessionManager_PrepareBaseDirFailureRefusesLaunch proves a runner that
// rejects the base dir stops the launch before the browser starts.
func TestSessionManager_PrepareBaseDirFailureRefusesLaunch(t *testing.T) {
	prev := activeBrowserRunner
	activeBrowserRunner = refusingRunner{}
	t.Cleanup(func() { activeBrowserRunner = prev })
	called := false
	prevLaunch := launchCobrowseProc
	launchCobrowseProc = func(string, string, LaunchOptions) (*cobrowseProc, error) {
		called = true
		return nil, errors.New("must not launch")
	}
	t.Cleanup(func() { launchCobrowseProc = prevLaunch })

	m := newCobrowseSessionManager(filepath.Join(t.TempDir(), "s"), 2)
	if _, err := m.StartSession(""); err == nil || !strings.Contains(err.Error(), "not private") {
		t.Fatalf("want refusal, got %v", err)
	}
	if called {
		t.Fatal("launch ran despite an untrusted base dir")
	}
	if len(m.List()) != 0 {
		t.Fatal("refused launch must not leave a session slot")
	}
}

type refusingRunner struct{ xvfbRunner }

func (refusingRunner) PrepareBaseDir(string) error { return errors.New("base dir not private") }
func (refusingRunner) SweepOrphans(string)         {}

func TestDeheadlessUserAgent(t *testing.T) {
	cases := map[string]string{
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/131.0.0.0 Safari/537.36":               "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36",
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/130.0.0.0 Safari/537.36 Edg/130.0.0.0": "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36 Edg/130.0.0.0",
		"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/129.0.0.0 Safari/537.36":                                 "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/129.0.0.0 Safari/537.36",
	}
	for in, want := range cases {
		if got := deheadlessUserAgent(in); got != want {
			t.Errorf("got %q\nwant %q", got, want)
		}
	}
}

func TestParseDevToolsActivePort(t *testing.T) {
	port, id, err := parseDevToolsActivePort([]byte("51234\n/devtools/browser/0b5d1c2e-aaaa-bbbb-cccc-1234567890ab\n"))
	if err != nil || port != 51234 || id != "0b5d1c2e-aaaa-bbbb-cccc-1234567890ab" {
		t.Fatalf("got %d %q %v", port, id, err)
	}
	for _, bad := range []string{"", "51234\n", "x\n/devtools/browser/a", "0\n/devtools/browser/a", "51234\n/devtools/page/a", "51234\n/devtools/browser/"} {
		if _, _, err := parseDevToolsActivePort([]byte(bad)); err == nil {
			t.Errorf("%q should not parse", bad)
		}
	}
}

func TestBuildChromeArgs_ProxyAndQuiet(t *testing.T) {
	args := buildChromeArgs(cobrowseLaunchOptions{debugPort: 0, profileDir: "/p", headless: true, proxyServer: "http://127.0.0.1:4000", quiet: true})
	for _, want := range []string{
		"--remote-debugging-port=0",
		"--proxy-server=http://127.0.0.1:4000",
		"--proxy-bypass-list=<-loopback>",
		"--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
		"--webrtc-ip-handling-policy=disable_non_proxied_udp",
		"--disable-extensions",
		"--disable-quic",
		"--disable-background-networking",
		"--disable-component-update",
	} {
		if !containsArg(args, want) {
			t.Errorf("missing %s in %v", want, args)
		}
	}
}

func TestVerifyCDPBrowserIDRejectsImpostor(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"webSocketDebuggerUrl":"ws://127.0.0.1:1/devtools/browser/other-id"}`)
	}))
	defer srv.Close()
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	if err := verifyCDPBrowserID(port, "our-id"); !errors.Is(err, errCDPImpostor) {
		t.Fatalf("want impostor, got %v", err)
	}
	if err := verifyCDPBrowserID(port, "other-id"); err != nil {
		t.Fatalf("matching id: %v", err)
	}
}

// recordingRunner records whether Launch was reached.
type recordingRunner struct {
	xvfbRunner
	launched *bool
}

func (r recordingRunner) Launch(string, string, LaunchOptions) (*cobrowseProc, error) {
	*r.launched = true
	return nil, errors.New("not launched in tests")
}

func TestDefaultLaunchValidatesStartURLBeforeAnyRunner(t *testing.T) {
	prev := activeBrowserRunner
	t.Cleanup(func() { activeBrowserRunner = prev })
	for _, bad := range []string{"--remote-allow-origins=*", "-x", "file:///etc/passwd", "javascript:alert(1)", "http://a.test/ x"} {
		launched := false
		activeBrowserRunner = recordingRunner{launched: &launched}
		if _, err := defaultLaunchCobrowseProc(t.TempDir(), bad, LaunchOptions{ProxyServer: "http://127.0.0.1:1", Quiet: true}); !errors.Is(err, ErrCobrowseURLNotAllowed) {
			t.Errorf("%q: want ErrCobrowseURLNotAllowed, got %v", bad, err)
		}
		if launched {
			t.Errorf("%q reached the runner", bad)
		}
	}
	launched := false
	activeBrowserRunner = recordingRunner{launched: &launched}
	_, _ = defaultLaunchCobrowseProc(t.TempDir(), "about:blank", LaunchOptions{})
	if !launched {
		t.Fatal("about:blank must reach the runner")
	}
}

// TestBuildChromeArgs_TerminatorLastWithAllOptions pins that every option,
// including the local-mode proxy and quiet flags, comes before the "--"
// switch terminator, and the start URL is the only thing after it.
func TestBuildChromeArgs_TerminatorLastWithAllOptions(t *testing.T) {
	args := buildChromeArgs(cobrowseLaunchOptions{
		debugPort: 0, profileDir: "/p", startURL: "https://a.test/", stealth: true, userAgent: "UA",
		headless: true, windowSize: "1280,720", proxyServer: "http://127.0.0.1:9", quiet: true,
		softwareGL: true, passwordStoreBasic: true, autoplayNoUserGesture: true,
	})
	if n := len(args); n < 2 || args[n-2] != "--" || args[n-1] != "https://a.test/" {
		t.Fatalf("want ... -- <url> at the end, got %v", args)
	}
	for _, a := range args[:len(args)-2] {
		if a == "--" {
			t.Fatalf("a second terminator before the end: %v", args)
		}
	}
	if args := buildChromeArgs(cobrowseLaunchOptions{profileDir: "/p", headless: true}); containsArg(args, "--") {
		t.Fatalf("no URL, no terminator: %v", args)
	}
}

func TestEnsurePrivateDirRechecksAfterCreate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("covered by TestWindowsBaseDirIsOwnerOnly")
	}
	dir := filepath.Join(t.TempDir(), "priv")
	if err := EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
		t.Fatalf("mode %o", fi.Mode().Perm())
	}
	// A dir someone else left group-writable is refused, not adopted.
	loose := filepath.Join(t.TempDir(), "loose")
	_ = os.Mkdir(loose, 0o777)
	_ = os.Chmod(loose, 0o777)
	if err := EnsurePrivateDir(loose); err == nil {
		t.Fatal("a group/other-writable dir must be refused")
	}
}
