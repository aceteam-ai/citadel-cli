//go:build linux

// internal/platform/cobrowse_realbrowser_linux_test.go
//
// Real-browser lifecycle tests for the Linux co-browse runner (citadel-cli#1546).
// Issue #1546 took four fix rounds because the unit tests used fakes that real
// Chrome did not match: Chrome moves itself into an app-*.scope, and with a
// fixed --remote-debugging-port it writes no DevToolsActivePort. These tests
// drive the real xvfbRunner (managed Xvfb plus Chrome on a fixed debug port).
//
// They are opt-in through CITADEL_REAL_BROWSER_TESTS=1, which only the
// "Linux co-browse (real browser)" CI job sets, so the default go test never
// starts a browser. Every test name contains "Cobrowse".
package platform

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A local PDF fixture proves a click reaches Chrome's per-session download
// policy. The real-browser CI job runs this with no account or external host.
func TestCobrowseRealBrowserSessionPDFDownload(t *testing.T) {
	e := newRealEnv(t)
	const pdf = "%PDF-1.4\n1 0 obj<</Type/Catalog>>endobj\n%%EOF\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/letter.pdf" {
			w.Header().Set("Content-Type", "application/pdf")
			w.Header().Set("Content-Disposition", `attachment; filename="correction.pdf"`)
			_, _ = w.Write([]byte(pdf))
			return
		}
		fmt.Fprint(w, `<a id="letter" href="/letter.pdf">Download correction</a>`)
	}))
	defer srv.Close()
	m := e.manager()
	st := startReal(t, m, srv.URL)
	if _, err := m.Click(st.ID, "#letter", nil, nil); err != nil {
		t.Fatalf("click PDF link: %v", err)
	}
	dir := filepath.Join(st.Profile, "downloads")
	var downloaded string
	if !waitUntilReal(10*time.Second, func() bool {
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 1 || !strings.HasSuffix(entries[0].Name(), "-correction.pdf") {
			return false
		}
		data, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
		if err != nil || string(data) != pdf {
			return false
		}
		downloaded = entries[0].Name()
		return true
	}) {
		entries, _ := os.ReadDir(dir)
		t.Fatalf("PDF did not appear as a named session download: %v", entries)
	}
	if downloaded == "" {
		t.Fatal("download filename missing")
	}
	if err := os.WriteFile(filepath.Join(dir, "partial.crdownload"), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(st.ID); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if _, err := os.Stat(st.Profile); !os.IsNotExist(err) {
		t.Fatalf("stopped throwaway session retained downloads: %v", err)
	}
}

// The synthetic red OTP is visible before capture protection and absent from
// the published screenshot. The test runs only in the isolated browser CI job.
func TestCobrowseRealBrowserMasksOneTimeCodeScreenshot(t *testing.T) {
	e := newRealEnv(t)
	const sentinel = "SYNTHETIC-CODE-2053"
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!doctype html><style>body{background:white}input{font:48px Arial;color:rgb(255,0,0);width:760px;height:90px}</style><input id="otp" autocomplete="one-time-code" value="`+sentinel+`"><input id="pw" type="password" value="`+sentinel+`">`)
	}))
	defer page.Close()
	m := e.manager()
	st := startReal(t, m, page.URL)
	if !waitUntilReal(10*time.Second, func() bool {
		got, err := m.ExtractBounded(st.ID, "#otp", []string{"value"}, 100)
		return err == nil && got.Attrs["value"] == sentinel
	}) {
		t.Fatal("synthetic input did not load")
	}
	redPixels := func(encoded string) int {
		t.Helper()
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		red := 0
		for y := img.Bounds().Min.Y; y < img.Bounds().Max.Y; y++ {
			for x := img.Bounds().Min.X; x < img.Bounds().Max.X; x++ {
				r, g, b, _ := img.At(x, y).RGBA()
				if r > 0xc000 && g < 0x6000 && b < 0x6000 {
					red++
				}
			}
		}
		return red
	}
	before, err := cdpCommand(st.DebugPort, "Page.captureScreenshot", map[string]any{"format": "png"})
	if err != nil || redPixels(before["data"].(string)) == 0 {
		t.Fatal("synthetic unmasked value is not visible; test cannot prove masking")
	}
	masked, err := m.Screenshot(st.ID)
	if err != nil {
		t.Fatal(err)
	}
	if redPixels(masked) != 0 {
		t.Fatal("published screenshot contains the synthetic one-time-code color")
	}
}

// realBrowserEnv opts into the real-browser tests.
const realBrowserEnv = "CITADEL_REAL_BROWSER_TESTS"

// requireRealBrowser skips unless the switch is on, and fails (rather than
// skips) when it is on but the machine cannot run the tests, so a broken CI
// image is loud.
func requireRealBrowser(t *testing.T) {
	t.Helper()
	if os.Getenv(realBrowserEnv) != "1" {
		t.Skipf("set %s=1 to run real-browser co-browse tests", realBrowserEnv)
	}
	if _, err := findChromium(); err != nil {
		t.Fatalf("%s is set but no Chrome/Chromium was found: %v", realBrowserEnv, err)
	}
	if !isCommandAvailable("Xvfb") {
		t.Fatalf("%s is set but Xvfb is not installed", realBrowserEnv)
	}
}

// realEnv is one isolated session base dir plus registry dir.
type realEnv struct {
	base, reg string
}

func newRealEnv(t *testing.T) realEnv {
	t.Helper()
	requireRealBrowser(t)
	t.Setenv("CITADEL_COBROWSE_CDP_WAIT_SECONDS", "90")
	root := t.TempDir()
	e := realEnv{base: filepath.Join(root, "sessions"), reg: filepath.Join(root, "registry")}
	if err := os.MkdirAll(e.base, 0o700); err != nil {
		t.Fatal(err)
	}
	// Registered after t.TempDir, so it runs after every session Stop (cleanups
	// are LIFO) and before the TempDir removal. Stop kills the main browser
	// process, but Chrome's helper processes (zygote, renderer, GPU, network)
	// can outlive it briefly and keep writing under the profile, which makes the
	// TempDir RemoveAll fail with "directory not empty" (citadel-cli#1706). Wait
	// for them to exit, then remove the tree ourselves with retries.
	t.Cleanup(func() {
		if !waitUntilReal(30*time.Second, func() bool { return len(procsMentioning(e.base)) == 0 }) {
			t.Logf("browser helper processes still reference %s after 30s: %v", e.base, procsMentioning(e.base))
		}
		var err error
		for i := 0; i < 50; i++ {
			if err = os.RemoveAll(e.base); err == nil {
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
		t.Logf("could not remove %s before TempDir cleanup: %v", e.base, err)
	})
	prev := registryDirResolver
	registryDirResolver = func() string { return e.reg }
	t.Cleanup(func() { registryDirResolver = prev })
	return e
}

// manager builds a node-wide style manager (it keeps registry records and can
// recover them) over the env's dirs. Calling it again simulates a fresh
// in-process manager, as after an exec restart.
func (e realEnv) manager() *CobrowseSessionManager {
	m := newCobrowseSessionManager(e.base, 2)
	m.useResolver = true
	return m
}

func testPage(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!doctype html><title>real browser page</title><h1 id="h">hello co-browse</h1>`)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// startReal starts a session and registers cleanup that stops it through m
// unless the test has already stopped or handed it off.
func startReal(t *testing.T, m *CobrowseSessionManager, url string) CobrowseSessionStatus {
	t.Helper()
	st, err := m.StartSession(url)
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	t.Cleanup(func() { _ = m.Stop(st.ID) })
	return st
}

// pidGone reports whether pid no longer exists as a live process.
func pidGone(pid int) bool {
	_, alive, err := procIdentity(pid)
	return err != nil || !alive
}

// procsMentioning lists PIDs whose command line contains needle.
func procsMentioning(needle string) []int {
	ents, _ := os.ReadDir("/proc")
	var out []int
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if err != nil {
			continue
		}
		if strings.Contains(string(raw), needle) {
			out = append(out, pid)
		}
	}
	return out
}

func waitUntilReal(d time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return cond()
}

func TestCobrowseRealBrowserLaunchNavigateScreenshot(t *testing.T) {
	e := newRealEnv(t)
	m := e.manager()
	st := startReal(t, m, testPage(t))

	rec, err := loadRecord(e.reg, st.ID)
	if err != nil {
		t.Fatalf("no registry record after launch: %v", err)
	}
	if rec.BrowserID == "" || rec.DebugPort == 0 || rec.BrowserPID == 0 || rec.XvfbPID == 0 {
		t.Fatalf("incomplete record: %+v", rec)
	}
	// Documents the Chrome behavior #1546 tripped over; informational only.
	if _, err := os.Stat(filepath.Join(st.Profile, devToolsActivePortFile)); err == nil {
		t.Log("Chrome wrote DevToolsActivePort with a fixed port on this version")
	} else {
		t.Log("Chrome wrote no DevToolsActivePort with a fixed port (expected)")
	}

	shot, err := m.Screenshot(st.ID)
	if err != nil || len(shot) < 100 {
		t.Fatalf("Screenshot: len=%d err=%v", len(shot), err)
	}
}

func TestCobrowseRealBrowserViewport(t *testing.T) {
	e := newRealEnv(t)
	m := e.manager()
	st, err := m.StartSessionWithViewport(testPage(t), nil, 390, 844)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.StopAll() })
	rec, err := loadRecord(e.reg, st.ID)
	if err != nil || !rec.ViewportConfigured || rec.ViewportWidth != 390 || rec.ViewportHeight != 844 {
		t.Fatalf("viewport state missing from recovery record: %+v, %v", rec, err)
	}
	for _, size := range []CobrowseDimensions{{390, 844}, {1024, 768}} {
		if size.Width != 390 {
			st, err = m.SetViewport(st.ID, size.Width, size.Height)
			if err != nil {
				t.Fatal(err)
			}
		}
		if st.Viewport == nil || *st.Viewport != size || st.PageScroll == nil {
			t.Fatalf("viewport status after resize: %+v", st)
		}
		shot, err := m.Screenshot(st.ID)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := base64.StdEncoding.DecodeString(shot)
		if err != nil {
			t.Fatal(err)
		}
		config, err := png.DecodeConfig(bytes.NewReader(raw))
		if err != nil || config.Width != size.Width || config.Height != size.Height {
			t.Fatalf("screenshot dimensions = %dx%d, %v; want %+v", config.Width, config.Height, err, size)
		}
	}
	rec, err = loadRecord(e.reg, st.ID)
	if err != nil || rec.ViewportWidth != 1024 || rec.ViewportHeight != 768 {
		t.Fatalf("resized viewport missing from recovery record: %+v, %v", rec, err)
	}
}

func TestCobrowseRealBrowserReadoptInSameProcess(t *testing.T) {
	e := newRealEnv(t)
	m1 := e.manager()
	st := startReal(t, m1, testPage(t))

	rec, err := loadRecord(e.reg, st.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The exec case: owner PID and start time are this process's.
	if rec.OwnerPID != os.Getpid() || rec.OwnerStart == 0 || rec.OwnerStart != currentOwnerIdentity() {
		t.Fatalf("record owner is not this process: %+v", rec)
	}
	// The recorded id must pass against the real Chrome, and a wrong one fail.
	if err := defaultAdoptCDPCheck(rec.DebugPort, st.Profile, rec.BrowserID); err != nil {
		t.Fatalf("browser id check against real Chrome: %v", err)
	}
	if err := defaultAdoptCDPCheck(rec.DebugPort, st.Profile, "not-the-id"); err == nil {
		t.Fatal("a wrong browser id must be refused")
	}

	// Drop m1 (never stopped here: the browser must survive) and recover in a
	// brand new manager.
	m2 := e.manager()
	m2.Recover()
	got, ok := m2.SessionStatus(st.ID)
	if !ok {
		t.Fatalf("session %s was not re-adopted", st.ID)
	}
	if got.State != SessionRunning || got.Generation != 2 {
		t.Fatalf("adopted status: state=%v generation=%d", got.State, got.Generation)
	}
	if _, err := m2.Screenshot(st.ID); err != nil {
		t.Fatalf("screenshot through the adopted session: %v", err)
	}
	if err := m2.Stop(st.ID); err != nil {
		t.Fatalf("stop adopted session: %v", err)
	}
	if !waitUntilReal(15*time.Second, func() bool { return pidGone(rec.BrowserPID) && pidGone(rec.XvfbPID) }) {
		t.Fatal("browser or Xvfb survived stopping the adopted session")
	}
}

func TestCobrowseRealBrowserRefusesMismatchedBrowserID(t *testing.T) {
	e := newRealEnv(t)
	m1 := e.manager()
	st := startReal(t, m1, testPage(t))

	rec, err := loadRecord(e.reg, st.ID)
	if err != nil {
		t.Fatal(err)
	}
	rec.BrowserID = "0000-recorded-id-that-chrome-does-not-have"
	if err := saveRecord(e.reg, rec); err != nil {
		t.Fatal(err)
	}

	m2 := e.manager()
	m2.Recover()
	if _, ok := m2.SessionStatus(st.ID); ok {
		t.Fatal("a session whose recorded browser id does not match was adopted")
	}
	after, err := loadRecord(e.reg, st.ID)
	if err != nil {
		t.Fatalf("record should be kept as expired: %v", err)
	}
	if after.State != RecordExpired {
		t.Fatalf("record state = %q, want %q", after.State, RecordExpired)
	}
}

func TestCobrowseRealBrowserStopLeavesNoProcesses(t *testing.T) {
	e := newRealEnv(t)
	m := e.manager()
	st := startReal(t, m, testPage(t))

	rec, err := loadRecord(e.reg, st.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(procsMentioning(st.Profile)) == 0 {
		t.Fatal("no process mentions the session profile while it runs; the leak check below would prove nothing")
	}
	if err := m.Stop(st.ID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !waitUntilReal(15*time.Second, func() bool {
		return pidGone(rec.BrowserPID) && pidGone(rec.XvfbPID) && len(procsMentioning(st.Profile)) == 0
	}) {
		t.Fatalf("processes left after Stop: browser=%v xvfb=%v profile users=%v",
			!pidGone(rec.BrowserPID), !pidGone(rec.XvfbPID), procsMentioning(st.Profile))
	}
	if !waitUntilReal(5*time.Second, func() bool { _, err := os.Lstat(st.Profile); return os.IsNotExist(err) }) {
		var left []string
		_ = filepath.WalkDir(st.Profile, func(p string, _ os.DirEntry, _ error) error { left = append(left, p); return nil })
		if len(left) > 40 {
			left = left[:40]
		}
		t.Fatalf("session dir still present; entries: %v", left)
	}
	if _, err := loadRecord(e.reg, st.ID); err == nil {
		t.Fatal("registry record left behind after Stop")
	}
}

// The systemd-scope launch path needs a user systemd manager, which GitHub
// hosted runners do not have. planCobrowseScope, the app-*.scope detection and
// the scope stop logic stay covered by cobrowse_scope_test.go.
func TestCobrowseRealBrowserSystemdScope(t *testing.T) {
	t.Skip("systemd scope path cannot run on GitHub-hosted runners (no user systemd manager); covered by cobrowse_scope_test.go")
}
