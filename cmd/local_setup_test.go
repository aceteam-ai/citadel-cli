package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/localaudit"
	"github.com/aceteam-ai/citadel-cli/internal/localviewer"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/spf13/cobra"
)

// setupFixture is a started setup server plus a client that has exchanged the
// one-time launch file for a cookie and bearer, like the user's browser.
type setupFixture struct {
	t      *testing.T
	srv    *localviewer.Server
	base   string
	cookie *http.Cookie
	bearer string
	home   string
	exe    string
	opened []string
	full   int

	// The "Connect this PC to AceTeam" seams; see local_setup_enroll_test.go.
	enroller *setupEnroller
	mu       sync.Mutex
	enrollFn func(context.Context, enrollOptions) (*enrollResult, error)
	runs     int
	optsFn   func() enrollOptions
	already  func(string) (string, string)
	check    func(string) error

	// C5 seams; see local_setup_posture_test.go. nodeDir is the fixture's
	// node config dir; connected is what the toggles see.
	nodeDir     string
	meetingDir  string
	connected   bool
	quarantined int
	disconnect  disconnectDeps
	worker      setupWorkerDeps
	workerView  *localviewer.SetupWorker
	revealed    []string
	revealErr   error
}

func newSetupFixture(t *testing.T, updates ...*setupUpdateDeps) *setupFixture {
	t.Helper()
	f := &setupFixture{t: t, home: t.TempDir(), exe: `C:\Users\demo\AppData\Local\Citadel\citadel.exe`}
	f.nodeDir = filepath.Join(f.home, "node")
	f.meetingDir = filepath.Join(f.home, "meeting")
	env := harnessEnv{goos: "linux", home: f.home}
	d := localSetupDeps{
		stateDir: func() string { return filepath.Join(f.home, "state") },
		env:      func() harnessEnv { return env },
		exe:      f.exe,
		openURL: func(u string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.opened = append(f.opened, u)
			return nil
		},
		now: func() time.Time { return time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC) },
		doctor: func(full bool) []localviewer.SetupCheck {
			if full {
				f.full++
			}
			return []localviewer.SetupCheck{
				{Status: "ok", What: "Browser", Detail: "Microsoft Edge at C:\\edge.exe"},
				{Status: "FAIL", What: "Viewer port", Detail: "cannot listen. Fix: check security software"},
				{Status: "ok", What: "Network", Detail: "Citadel makes no calls of its own (no account)"},
			}
		},
		enroll: func(ctx context.Context, o enrollOptions) (*enrollResult, error) {
			f.mu.Lock()
			f.runs++
			run := f.enrollFn
			f.mu.Unlock()
			return run(ctx, o)
		},
		enrollOptions: func() enrollOptions {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.optsFn()
		},
		enrollAlready: func(dir string) (string, string) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.already(dir)
		},
		enrollCheck: func(dir string) error {
			f.mu.Lock()
			check := f.check
			f.mu.Unlock()
			if check == nil {
				return nil
			}
			return check(dir)
		},
		reveal: &setupRevealDeps{
			env:       func() harnessEnv { return env },
			logDir:    func() (string, error) { return "/demo/logs", nil },
			workspace: func() string { return "/demo/workspace" },
			show:      func(p string) error { f.revealed = append(f.revealed, p); return f.revealErr },
		},
		connection: func() localviewer.SetupConnection {
			f.mu.Lock()
			defer f.mu.Unlock()
			if !f.connected {
				return localviewer.SetupConnection{}
			}
			return localviewer.SetupConnection{Registered: true, NodeName: "demo-node", OrgName: "Demo Org"}
		},
		workerState: func() *localviewer.SetupWorker {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.workerView
		},
		posture: func(dir string) error { return writeSetupPosture(dir, f.meetingDir) },
		quarantine: func() {
			f.mu.Lock()
			f.quarantined++
			f.mu.Unlock()
		},
		nodePerms: func(busy func() bool) *localviewer.NodePermissionHooks {
			return newNodePermissionHooks(nodePermissionDeps{
				dir: func() string { return f.nodeDir },
				connected: func() bool {
					f.mu.Lock()
					defer f.mu.Unlock()
					return f.connected
				},
				workspace:       func() string { return filepath.Join(f.home, "citadel-node", "workspace") },
				authorizedRoots: func() []string { return config.LoadRootsFrom(f.nodeDir).Roots },
				busy:            busy,
				via:             "setup_page",
			})
		},
		disconnect: func() localviewer.SetupActionResult {
			f.mu.Lock()
			d := f.disconnect
			f.mu.Unlock()
			return disconnectThisPC(d)
		},
		worker: func(offered func() bool) setupWorkerDeps {
			f.mu.Lock()
			w := f.worker
			f.mu.Unlock()
			w.offered = offered
			return w
		},
	}
	// Nothing reaches this machine: every C5 side effect is a refusing fake
	// unless a test replaces it.
	nothing := errors.New("fixture: not set up")
	f.disconnect = disconnectDeps{
		stopWorker:        func() (bool, error) { return false, nothing },
		disableAutostart:  func() (bool, error) { return false, nothing },
		logout:            func() (logoutOutcome, error) { return logoutOutcome{}, nothing },
		removeCredentials: func() (bool, error) { return false, nothing },
	}
	f.worker = setupWorkerDeps{
		goos: "windows",
		registered: func() bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.connected
		},
		postureHolds:    func() bool { return setupPostureHolds(f.nodeDir) },
		releaseNetwork:  func() error { return nothing },
		enableAutostart: func() error { return nothing },
		start:           func(context.Context) error { return nothing },
		stop:            func() error { return nothing },
		state: func() *localviewer.SetupWorker {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.workerView
		},
	}
	// The default enrollment never touches the network: it reports a code
	// and waits to be canceled.
	f.enrollFn = waitingFakeEnroll
	f.optsFn = func() enrollOptions {
		return enrollOptions{AuthServiceURL: "https://auth.example.test", ConfigDir: f.nodeDir}
	}
	f.already = func(string) (string, string) { return "", "" }
	if len(updates) != 0 {
		d.updates = updates[0]
	}
	f.srv, f.enroller = newLocalSetupServer(d)
	t.Cleanup(func() { f.enroller.Shutdown(5 * time.Second) })
	if err := f.srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.srv.Close)
	if err := f.srv.Open(); err != nil || len(f.opened) != 1 {
		t.Fatalf("open: %v %v", err, f.opened)
	}
	launch, _ := os.ReadFile(f.opened[0])
	link := regexp.MustCompile(`http://127\.0\.0\.1:\d+/open\?code=[0-9a-f]+`).FindString(string(launch))
	if link == "" || strings.Contains(f.opened[0], "code=") {
		t.Fatal("the code must be only in the owner-only launch file")
	}
	f.base = link[:strings.Index(link, "/open")]
	resp, err := http.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	m := regexp.MustCompile(`name="bearer" content="([0-9a-f]+)"`).FindSubmatch(page)
	if resp.StatusCode != 200 || len(resp.Cookies()) != 1 || m == nil {
		t.Fatalf("exchange: %d", resp.StatusCode)
	}
	f.cookie, f.bearer = resp.Cookies()[0], string(m[1])
	return f
}

func (f *setupFixture) do(method, path, body string, hdr map[string]string, cookie bool) *http.Response {
	f.t.Helper()
	req, _ := http.NewRequest(method, f.base+path, strings.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	if cookie {
		req.AddCookie(f.cookie)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func (f *setupFixture) good() map[string]string {
	return map[string]string{"Origin": f.base, "X-Citadel-CSRF": f.bearer, "Content-Type": "application/json"}
}

func TestSetupRoutesAreGuarded(t *testing.T) {
	f := newSetupFixture(t)
	if err := os.MkdirAll(filepath.Join(f.home, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	codex := filepath.Join(f.home, ".codex", "config.toml")
	body := `{"confirm":true,"path":` + jsonString(codex) + `}`
	replace := `{"confirm":true,"replace":true,"path":` + jsonString(codex) + `,"confirm_replace":` + jsonString(codex) + `}`
	show := `{"confirm":true,"target":"workspace"}`
	with := func(k, v string) map[string]string {
		h := f.good()
		if v == "" {
			delete(h, k)
		} else {
			h[k] = v
		}
		return h
	}
	cases := []struct {
		name, method, path, body string
		hdr                      map[string]string
		cookie                   bool
	}{
		{"state without bearer", "GET", "/api/setup/state", "", with("X-Citadel-CSRF", ""), true},
		{"state with wrong bearer", "GET", "/api/setup/state", "", with("X-Citadel-CSRF", "nope"), true},
		{"state with foreign origin", "GET", "/api/setup/state", "", with("Origin", "http://attacker.test"), true},
		{"state without cookie", "GET", "/api/setup/state", "", f.good(), false},
		{"connect without bearer", "POST", "/api/setup/connect/codex", body, with("X-Citadel-CSRF", ""), true},
		{"connect with foreign origin", "POST", "/api/setup/connect/codex", body, with("Origin", "http://attacker.test"), true},
		{"connect without origin", "POST", "/api/setup/connect/codex", body, with("Origin", ""), true},
		{"connect cross-site", "POST", "/api/setup/connect/codex", body, with("Sec-Fetch-Site", "cross-site"), true},
		{"connect without cookie", "POST", "/api/setup/connect/codex", body, f.good(), false},
		{"doctor without bearer", "POST", "/api/setup/doctor", "{}", with("X-Citadel-CSRF", ""), true},
		{"open-viewer without bearer", "POST", "/api/setup/open-viewer", "{}", with("X-Citadel-CSRF", ""), true},
		{"wrong host", "GET", "/api/setup/state", "", f.good(), true},
		// Connect this PC to AceTeam (#1867 C2); TestSetupEnrollRoutesAreGuarded
		// covers every route and case, with positive controls.
		{"enroll start with foreign origin", "POST", "/api/setup/enroll/start", `{"confirm":true}`, with("Origin", "http://attacker.test"), true},
		{"enroll start without bearer", "POST", "/api/setup/enroll/start", `{"confirm":true}`, with("X-Citadel-CSRF", ""), true},
		{"enroll start without cookie", "POST", "/api/setup/enroll/start", `{"confirm":true}`, f.good(), false},
		{"enroll start cross-site", "POST", "/api/setup/enroll/start", `{"confirm":true}`, with("Sec-Fetch-Site", "cross-site"), true},
		{"enroll state without bearer", "GET", "/api/setup/enroll/state", "", with("X-Citadel-CSRF", ""), true},
		{"enroll cancel with foreign origin", "POST", "/api/setup/enroll/cancel", `{"confirm":true}`, with("Origin", "http://attacker.test"), true},
		{"enroll qr without cookie", "GET", "/api/setup/enroll/qr", "", f.good(), false},
		// Posture, grant, worker and Disconnect (#1867 C5).
		{"node permissions without bearer", "GET", "/api/node-permissions", "", with("X-Citadel-CSRF", ""), true},
		{"grant without cookie", "POST", "/api/node-permissions", `{"confirm":true,"surface":"files","enabled":true}`, f.good(), false},
		{"grant with foreign origin", "POST", "/api/node-permissions", `{"confirm":true,"surface":"files","enabled":true}`, with("Origin", "http://attacker.test"), true},
		{"grant cross-site", "POST", "/api/node-permissions", `{"confirm":true,"surface":"shell","enabled":true,"confirm_shell":true}`, with("Sec-Fetch-Site", "cross-site"), true},
		{"grant without bearer", "POST", "/api/node-permissions", `{"confirm":true,"surface":"files","enabled":true}`, with("X-Citadel-CSRF", ""), true},
		{"passcode without cookie", "POST", "/api/node-passcode", `{"confirm":true,"passcode":"2468"}`, f.good(), false},
		{"passcode without bearer", "POST", "/api/node-passcode", `{"confirm":true,"passcode":"2468"}`, with("X-Citadel-CSRF", ""), true},
		{"passcode with foreign origin", "POST", "/api/node-passcode", `{"confirm":true,"passcode":"2468"}`, with("Origin", "http://attacker.test"), true},
		{"passcode cross-site", "POST", "/api/node-passcode", `{"confirm":true,"passcode":"2468"}`, with("Sec-Fetch-Site", "cross-site"), true},
		{"worker start with foreign origin", "POST", "/api/setup/worker/start", `{"confirm":true}`, with("Origin", "http://attacker.test"), true},
		{"worker start without bearer", "POST", "/api/setup/worker/start", `{"confirm":true}`, with("X-Citadel-CSRF", ""), true},
		// Pause and Resume (#2137).
		{"worker pause without cookie", "POST", "/api/setup/worker/pause", `{"confirm":true}`, f.good(), false},
		{"worker pause without bearer", "POST", "/api/setup/worker/pause", `{"confirm":true}`, with("X-Citadel-CSRF", ""), true},
		{"worker pause with foreign origin", "POST", "/api/setup/worker/pause", `{"confirm":true}`, with("Origin", "http://attacker.test"), true},
		{"worker pause without origin", "POST", "/api/setup/worker/pause", `{"confirm":true}`, with("Origin", ""), true},
		{"worker pause cross-site", "POST", "/api/setup/worker/pause", `{"confirm":true}`, with("Sec-Fetch-Site", "cross-site"), true},
		{"worker resume without cookie", "POST", "/api/setup/worker/resume", `{"confirm":true}`, f.good(), false},
		{"worker resume without bearer", "POST", "/api/setup/worker/resume", `{"confirm":true}`, with("X-Citadel-CSRF", ""), true},
		{"worker resume with foreign origin", "POST", "/api/setup/worker/resume", `{"confirm":true}`, with("Origin", "http://attacker.test"), true},
		{"worker resume without origin", "POST", "/api/setup/worker/resume", `{"confirm":true}`, with("Origin", ""), true},
		{"worker resume cross-site", "POST", "/api/setup/worker/resume", `{"confirm":true}`, with("Sec-Fetch-Site", "cross-site"), true},
		// Small actions (#2140 S2).
		{"replace without bearer", "POST", "/api/setup/connect/codex", replace, with("X-Citadel-CSRF", ""), true},
		{"replace cross-site", "POST", "/api/setup/connect/codex", replace, with("Sec-Fetch-Site", "cross-site"), true},
		{"update enable without cookie", "POST", "/api/setup/update/enable", `{"confirm":true}`, f.good(), false},
		{"update enable without bearer", "POST", "/api/setup/update/enable", `{"confirm":true}`, with("X-Citadel-CSRF", ""), true},
		{"update enable with foreign origin", "POST", "/api/setup/update/enable", `{"confirm":true}`, with("Origin", "http://attacker.test"), true},
		{"update enable without origin", "POST", "/api/setup/update/enable", `{"confirm":true}`, with("Origin", ""), true},
		{"update enable cross-site", "POST", "/api/setup/update/enable", `{"confirm":true}`, with("Sec-Fetch-Site", "cross-site"), true},
		{"reveal without cookie", "POST", "/api/setup/reveal", show, f.good(), false},
		{"reveal without bearer", "POST", "/api/setup/reveal", show, with("X-Citadel-CSRF", ""), true},
		{"reveal with foreign origin", "POST", "/api/setup/reveal", show, with("Origin", "http://attacker.test"), true},
		{"reveal without origin", "POST", "/api/setup/reveal", show, with("Origin", ""), true},
		{"reveal cross-site", "POST", "/api/setup/reveal", show, with("Sec-Fetch-Site", "cross-site"), true},
		{"disconnect without cookie", "POST", "/api/setup/disconnect", `{"confirm":true}`, f.good(), false},
		{"disconnect cross-site", "POST", "/api/setup/disconnect", `{"confirm":true}`, with("Sec-Fetch-Site", "cross-site"), true},
		{"disconnect without origin", "POST", "/api/setup/disconnect", `{"confirm":true}`, with("Origin", ""), true},
	}
	for _, c := range cases {
		req, _ := http.NewRequest(c.method, f.base+c.path, strings.NewReader(c.body))
		for k, v := range c.hdr {
			req.Header.Set(k, v)
		}
		if c.cookie {
			req.AddCookie(f.cookie)
		}
		if c.name == "wrong host" {
			req.Host = "attacker.test"
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: want 403, got %d", c.name, resp.StatusCode)
		}
	}
	if _, err := os.Stat(codex); err == nil {
		t.Fatal("a refused request wrote the config")
	}
	if len(f.revealed) != 0 {
		t.Fatalf("a refused request opened %v", f.revealed)
	}
	if n := f.runCount(); n != 0 {
		t.Fatalf("a refused request started %d enrollment(s)", n)
	}
	// The viewer routes do not exist on the setup server, and the old mint
	// route is not served here.
	if r := f.do("GET", "/api/state", "", f.good(), true); r.StatusCode != http.StatusNotFound {
		t.Errorf("viewer state route on the setup server: %d", r.StatusCode)
	}
}

func jsonString(s string) string { b, _ := json.Marshal(s); return string(b) }

func TestSetupConnectMergesAndBacksUpLikeConfigWrite(t *testing.T) {
	f := newSetupFixture(t)
	dir := filepath.Join(f.home, ".copilot")
	_ = os.MkdirAll(dir, 0o700)
	path := filepath.Join(dir, "mcp-config.json")
	orig := `{"theme":"dark","mcpServers":{"other":{"command":"x"}}}`
	_ = os.WriteFile(path, []byte(orig), 0o600)

	// The same file through the CLI path, for comparison.
	cliHome := t.TempDir()
	_ = os.MkdirAll(filepath.Join(cliHome, ".copilot"), 0o700)
	cliPath := filepath.Join(cliHome, ".copilot", "mcp-config.json")
	_ = os.WriteFile(cliPath, []byte(orig), 0o600)
	var out bytes.Buffer
	if err := runLocalConfig("copilot", f.exe, harnessEnv{goos: "linux", home: cliHome}, true, true, false, strings.NewReader(""), &out, time.Now()); err != nil {
		t.Fatal(err)
	}

	st := f.state()
	var app localviewer.SetupApp
	for _, a := range st.Apps {
		if a.Name == "copilot" {
			app = a
		}
	}
	if app.State != "available" || app.Path != path {
		t.Fatalf("copilot should be available at %s: %+v", path, app)
	}
	// A stale page (different path) is refused.
	r := f.do("POST", "/api/setup/connect/copilot", `{"confirm":true,"path":"/elsewhere"}`, f.good(), true)
	if r.StatusCode != http.StatusConflict {
		t.Fatalf("stale path: %d", r.StatusCode)
	}
	// So is a request that does not confirm.
	if r := f.do("POST", "/api/setup/connect/copilot", `{"path":`+jsonString(path)+`}`, f.good(), true); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("no confirm: %d", r.StatusCode)
	}
	r = f.do("POST", "/api/setup/connect/copilot", `{"confirm":true,"path":`+jsonString(path)+`}`, f.good(), true)
	var res localviewer.SetupConnectResult
	_ = json.NewDecoder(r.Body).Decode(&res)
	if r.StatusCode != 200 || res.Outcome != "written" || !res.Backup || !strings.Contains(res.NextStep, "restart GitHub Copilot CLI") {
		t.Fatalf("connect: %d %+v", r.StatusCode, res)
	}
	got, _ := os.ReadFile(path)
	want, _ := os.ReadFile(cliPath)
	if !jsonEq(got, want) {
		t.Fatalf("setup merge differs from local config --write:\n%s\n%s", got, want)
	}
	baks, _ := filepath.Glob(path + ".bak-*")
	if len(baks) != 1 {
		t.Fatalf("want one backup, got %v", baks)
	}
	if b, _ := os.ReadFile(baks[0]); string(b) != orig {
		t.Fatal("backup is not the original file")
	}
	// Again: nothing to change. The page now reads connected.
	r = f.do("POST", "/api/setup/connect/copilot", `{"confirm":true,"path":`+jsonString(path)+`}`, f.good(), true)
	_ = json.NewDecoder(r.Body).Decode(&res)
	if res.Outcome != "already" {
		t.Fatalf("second connect: %+v", res)
	}
}

func jsonEq(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && jsonString2(x) == jsonString2(y)
}
func jsonString2(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestSetupConnectDoesNotReplaceADifferentEntry(t *testing.T) {
	f := newSetupFixture(t)
	dir := filepath.Join(f.home, ".copilot")
	_ = os.MkdirAll(dir, 0o700)
	path := filepath.Join(dir, "mcp-config.json")
	orig := `{"mcpServers":{"citadel":{"command":"old"}}}`
	_ = os.WriteFile(path, []byte(orig), 0o600)
	r := f.do("POST", "/api/setup/connect/copilot", `{"confirm":true,"path":`+jsonString(path)+`}`, f.good(), true)
	var res localviewer.SetupConnectResult
	_ = json.NewDecoder(r.Body).Decode(&res)
	if res.Outcome != "declined" || !strings.Contains(res.Message, "local config copilot --write") {
		t.Fatalf("%+v", res)
	}
	if b, _ := os.ReadFile(path); string(b) != orig {
		t.Fatal("a different entry was replaced by a click that did not consent to it")
	}
}

func (f *setupFixture) state() (st struct {
	Checks       []localviewer.SetupCheck   `json:"checks"`
	Apps         []localviewer.SetupApp     `json:"apps"`
	Sessions     []localviewer.SetupSession `json:"sessions"`
	SessionsNote string                     `json:"sessions_note"`
	MaxSessions  int                        `json:"max_sessions"`
	GenericEntry string                     `json:"generic_entry"`
	// DisconnectAvailable shows Disconnect this PC (#1867 C5).
	DisconnectAvailable bool `json:"disconnect_available"`
}) {
	f.t.Helper()
	r := f.do("GET", "/api/setup/state", "", f.good(), true)
	if r.StatusCode != 200 {
		f.t.Fatalf("state: %d", r.StatusCode)
	}
	_ = json.NewDecoder(r.Body).Decode(&st)
	return st
}

func TestSetupStateRendersDoctorAppsLimitAndGenericEntry(t *testing.T) {
	f := newSetupFixture(t)
	_ = os.MkdirAll(filepath.Join(f.home, ".codex"), 0o700)
	st := f.state()
	if len(st.Checks) != 3 || st.Checks[1].Status != "FAIL" || !strings.Contains(st.Checks[1].Detail, "Fix:") {
		t.Fatalf("doctor results: %+v", st.Checks)
	}
	// The page has a Connect to AceTeam button, so its "no calls" line says
	// that button is the exception (#1867 C2).
	if !strings.HasSuffix(st.Checks[2].Detail, setupNetworkCheckSuffix) {
		t.Fatalf("network check on the setup page: %q", st.Checks[2].Detail)
	}
	states := map[string]string{}
	for _, a := range st.Apps {
		states[a.Name] = a.State
	}
	if states["codex"] != "available" || states["copilot"] != "not_found" || states["claude-desktop"] != "not_found" {
		t.Fatalf("app states: %v", states)
	}
	if st.MaxSessions != 2 {
		t.Fatalf("limit: %d", st.MaxSessions)
	}
	if !strings.Contains(st.GenericEntry, `"mcpServers"`) || !strings.Contains(st.GenericEntry, `"local"`) {
		t.Fatalf("generic entry: %s", st.GenericEntry)
	}
	if st.SessionsNote == "" {
		t.Fatal("with no co-browse owner running the page should say so")
	}
	// The full check is a separate, explicit request.
	if f.full != 0 {
		t.Fatal("the state poll must not start a test browser")
	}
	if r := f.do("POST", "/api/setup/doctor", "{}", f.good(), true); r.StatusCode != 200 || f.full != 1 {
		t.Fatalf("full check: %d %d", r.StatusCode, f.full)
	}
	// The page itself and its script are served, and carry no secret.
	page := f.do("GET", "/", "", nil, true)
	b, _ := io.ReadAll(page.Body)
	if page.StatusCode != 200 || !strings.Contains(string(b), "Citadel") || strings.Contains(string(b), f.bearer) {
		t.Fatalf("setup page: %d", page.StatusCode)
	}
	if js := f.do("GET", "/assets/setup.js", "", nil, true); js.StatusCode != 200 {
		t.Fatalf("setup.js: %d", js.StatusCode)
	}
}

func TestSetupListsSessionsFromTheRunningOwner(t *testing.T) {
	ownerDir := t.TempDir()
	rt := newLocalCobrowseRuntime(localCobrowseOptions{
		ownerDir: func() string { return ownerDir }, browser: newCmdFakeBrowser(), policy: allowAllURLs,
		viewer: true, openURL: func(string) error { return nil },
	})
	defer rt.close()
	resp := runLocalBridge(t, rt, nil, call(1, "local_cobrowse_start", map[string]any{"goal": "demo"}))
	if _, isErr := toolResult(t, resp["1"]); isErr {
		t.Fatalf("start: %v", resp["1"])
	}
	sess, max, err := localviewer.RequestSummary(context.Background(), ownerDir, nil)
	if err != nil || len(sess) != 1 || sess[0].Goal != "demo" || max != 2 {
		t.Fatalf("summary: %v %v %d", sess, err, max)
	}
}

func TestExplorerLaunchDetection(t *testing.T) {
	orig := consoleProcessCount
	t.Cleanup(func() { consoleProcessCount = orig })
	for _, c := range []struct {
		n    int
		err  error
		want bool
	}{{1, nil, true}, {2, nil, false}, {3, nil, false}, {0, errors.New("no console"), false}} {
		consoleProcessCount = func() (int, error) { return c.n, c.err }
		if got := launchedFromExplorer(); got != c.want {
			t.Errorf("count %d err %v: got %v", c.n, c.err, got)
		}
	}
}

func TestBareCitadelOpensSetupOnlyFromExplorer(t *testing.T) {
	origCount, origRun := consoleProcessCount, bareRunLocalSetupFn
	origTTY, origState, origCreds := bareStdoutIsTTYFn, bareHasMeshStateFn, bareHasDeviceCredentialsFn
	t.Cleanup(func() {
		consoleProcessCount, bareRunLocalSetupFn = origCount, origRun
		bareStdoutIsTTYFn, bareHasMeshStateFn, bareHasDeviceCredentialsFn = origTTY, origState, origCreds
	})
	bareStdoutIsTTYFn = func() bool { return false }
	bareHasMeshStateFn = func() bool { return false }
	bareHasDeviceCredentialsFn = func() bool { return false }
	opened := 0
	bareRunLocalSetupFn = func(io.Writer) error { opened++; return nil }

	consoleProcessCount = func() (int, error) { return 1, nil }
	runRootCitadel(&cobra.Command{}, nil)
	if opened != 1 {
		t.Fatalf("a lone console process should open setup, opened=%d", opened)
	}
	consoleProcessCount = func() (int, error) { return 2, nil } // started from a terminal
	runRootCitadel(&cobra.Command{}, nil)
	if opened != 1 {
		t.Fatal("a terminal launch must not open setup")
	}
}

func TestRunLocalSetupStopsWhenTheWindowCloses(t *testing.T) {
	f := &setupFixture{home: t.TempDir()}
	opened := make(chan string, 1)
	d := localSetupDeps{
		stateDir: func() string { return f.home },
		env:      func() harnessEnv { return harnessEnv{goos: "linux", home: f.home} },
		exe:      "citadel", now: time.Now,
		openURL: func(u string) error { opened <- u; return nil },
		doctor:  func(bool) []localviewer.SetupCheck { return nil },
	}
	ctx, cancel := context.WithCancel(context.Background())
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- runLocalSetup(ctx, d, &out) }()
	<-opened
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Setup is open in your browser. Close this window to stop.") {
		t.Fatalf("console line: %q", out.String())
	}
	if m, _ := filepath.Glob(filepath.Join(f.home, localviewer.SetupDirName, "open-*.html")); len(m) != 0 {
		t.Fatalf("launch file left behind: %v", m)
	}
}

func TestAppHostedSetupHandshakeAndEOF(t *testing.T) {
	home := t.TempDir()
	opened := 0
	d := localSetupDeps{
		stateDir: func() string { return home },
		env:      func() harnessEnv { return harnessEnv{goos: "windows", home: home} },
		exe:      "citadel.exe",
		now:      time.Now,
		openURL:  func(string) error { opened++; return nil },
		doctor:   func(bool) []localviewer.SetupCheck { return nil },
	}
	inReader, inWriter := io.Pipe()
	outReader, outWriter := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- runAppHostedLocalSetup(context.Background(), d, outWriter, inReader)
		_ = outWriter.Close()
	}()
	reader := bufio.NewReader(outReader)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var handshake struct {
		URL     string `json:"url"`
		Version string `json:"version"`
		PID     int    `json:"pid"`
	}
	if err := json.Unmarshal(line, &handshake); err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(handshake.URL)
	if err != nil || parsed.Hostname() != "127.0.0.1" || parsed.Path != "/open" || parsed.Query().Get("code") == "" ||
		handshake.Version != Version || handshake.PID != os.Getpid() {
		t.Fatalf("invalid app handshake: %+v, parse error %v", handshake, err)
	}
	if opened != 0 {
		t.Fatal("app-hosted mode opened a browser")
	}
	resp, err := (&http.Client{Timeout: 2 * time.Second}).Get(handshake.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("setup page status = %d", resp.StatusCode)
	}
	if files, _ := filepath.Glob(filepath.Join(home, localviewer.SetupDirName, "open-*.html")); len(files) != 0 {
		t.Fatalf("app-hosted mode wrote browser launch files: %v", files)
	}
	_ = inWriter.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("setup did not stop after stdin EOF")
	}
	remaining, err := io.ReadAll(reader)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("extra stdout after handshake: %q, error %v", remaining, err)
	}
	if _, err := os.Stat(filepath.Join(home, localviewer.SetupDirName, localviewer.TokenFile)); !os.IsNotExist(err) {
		t.Fatalf("setup token file remains after EOF: %v", err)
	}
}

func TestSecondSetupHandsOffToApp(t *testing.T) {
	home := t.TempDir()
	opened, focused := 0, 0
	d := localSetupDeps{
		stateDir: func() string { return home },
		env:      func() harnessEnv { return harnessEnv{goos: "windows", home: home} },
		exe:      "citadel.exe",
		now:      time.Now,
		openURL:  func(string) error { opened++; return nil },
		focusApp: func() error { focused++; return nil },
		doctor:   func(bool) []localviewer.SetupCheck { return nil },
	}
	inReader, inWriter := io.Pipe()
	outReader, outWriter := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- runAppHostedLocalSetup(context.Background(), d, outWriter, inReader)
		_ = outWriter.Close()
	}()
	reader := bufio.NewReader(outReader)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var handshake struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(line, &handshake); err != nil {
		t.Fatal(err)
	}
	var normalOut bytes.Buffer
	if err := runLocalSetup(context.Background(), d, &normalOut); err != nil {
		t.Fatal(err)
	}
	if focused != 1 || opened != 0 || normalOut.Len() != 0 {
		t.Fatalf("handoff: focused %d, opened %d, output %q", focused, opened, normalOut.String())
	}
	if !localviewer.AppHostedSetupActive(context.Background(), home, nil) {
		t.Fatal("the first app-hosted setup server was replaced")
	}
	_ = inWriter.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, reader)
}

func TestAppHostedSetupCommandUsesTheHiddenMode(t *testing.T) {
	flag := localSetupCmd.Flags().Lookup("app-hosted")
	if flag == nil || !flag.Hidden {
		t.Fatal("app-hosted setup flag must be registered and hidden")
	}
	oldDeps, oldInput, oldMode := localSetupDepsFn, localSetupInput, localSetupAppHosted
	t.Cleanup(func() {
		localSetupDepsFn, localSetupInput, localSetupAppHosted = oldDeps, oldInput, oldMode
	})
	home := t.TempDir()
	localSetupDepsFn = func() (localSetupDeps, error) {
		return localSetupDeps{
			stateDir: func() string { return home },
			env:      func() harnessEnv { return harnessEnv{goos: "windows", home: home} },
			exe:      "citadel.exe",
			now:      time.Now,
			openURL:  func(string) error { t.Fatal("command opened browser"); return nil },
			doctor:   func(bool) []localviewer.SetupCheck { return nil },
		}, nil
	}
	localSetupInput = strings.NewReader("")
	localSetupAppHosted = true
	var out bytes.Buffer
	if err := runLocalSetupCommand(&out); err != nil {
		t.Fatal(err)
	}
	var handshake struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &handshake); err != nil || !strings.Contains(handshake.URL, "/open?code=") {
		t.Fatalf("command handshake: %q, error %v", out.String(), err)
	}
}

func TestMousetrapDisabledSoExplorerLaunchReachesOurCode(t *testing.T) {
	if cobra.MousetrapHelpText != "" {
		t.Fatalf("cobra would exit before runRootCitadel on an Explorer launch: %q", cobra.MousetrapHelpText)
	}
}

func TestSetupPollDoesNotProbeOwnerOrAudit(t *testing.T) {
	owner, audit := 0, 0
	dd := localDoctorDeps{
		discover: func() (platform.BrowserInfo, error) { return platform.BrowserInfo{Kind: "chrome", Path: "/x"}, nil },
		bindTest: func() error { return nil },
		vault:    func() (bool, error) { return false, nil },
		owner:    func() error { owner++; return nil },
		audit:    func() (localaudit.VerifyResult, error) { audit++; return localaudit.VerifyResult{}, nil },
	}
	doctor := newCachedSetupDoctor(func(full bool) []localviewer.SetupCheck {
		checks, _ := collectLocalDoctor(dd)
		out := make([]localviewer.SetupCheck, len(checks))
		for i, c := range checks {
			out[i] = setupCheck(c)
		}
		return out
	})
	if owner != 1 || audit != 1 {
		t.Fatalf("setup start should run the doctor once: %d %d", owner, audit)
	}
	for i := 0; i < 5; i++ {
		if len(doctor(false)) == 0 {
			t.Fatal("poll returned no cached checks")
		}
	}
	if owner != 1 || audit != 1 {
		t.Fatalf("polling probed the owner lock or audit chain: %d %d", owner, audit)
	}
	doctor(true)
	if owner != 2 || audit != 2 {
		t.Fatalf("full check should rerun the probes: %d %d", owner, audit)
	}
}

func TestRunRootCitadelHasNoDiscoveryCalls(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "local_setup.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{
		"launchedFromExplorer": true, "bareRunLocalSetupFn": true, "cmd.OutOrStdout": true,
		"fmt.Fprintf": true, "runBareCitadel": true,
	}
	found := false
	for _, declaration := range file.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || function.Name.Name != "runRootCitadel" {
			continue
		}
		found = true
		ast.Inspect(function.Body, func(node ast.Node) bool {
			if call, ok := node.(*ast.CallExpr); ok && !allowed[passcodeWiringName(call.Fun)] {
				t.Fatalf("root dispatcher added behavior: %s", passcodeWiringName(call.Fun))
			}
			return true
		})
	}
	if !found {
		t.Fatal("runRootCitadel missing")
	}
}
