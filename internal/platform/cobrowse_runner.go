// internal/platform/cobrowse_runner.go
//
// Browser runners for co-browse sessions (aceteam#13503 S1, citadel-cli#1548).
//
// The session manager (cobrowse_session.go), the CDP actions, the screencast
// bridge and the encrypted profile are shared across operating systems. What
// differs per OS is how a browser is found, launched, tied to the owning
// process's lifetime, and how a crashed owner's leftovers are reclaimed. That
// is the browserRunner interface below.
//
//   - xvfbRunner is the existing Linux path: a headed Chromium on its own
//     managed Xvfb display, with the /proc-verified PID sweep. Its behavior is
//     unchanged by the introduction of this interface.
//   - windowsHeadlessRunner (cobrowse_runner_windows.go) runs Chrome or Edge in
//     new headless mode inside a kill-on-close Job Object, so the browser never
//     takes over the user's screen and never outlives its owner.
//
// The runner's Stop half is the returned cobrowseProc.stop closure, which
// already owns per-launch teardown; there is no separate Stop method.
package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/browserurl"
)

// EnvCobrowseBrowser pins the browser executable a co-browse session launches.
// When set, discovery uses exactly this path and fails if it does not exist; it
// never silently falls back to another browser. On Windows the value may also be
// a browser name (chrome or edge, case-insensitive), resolved through the normal
// discovery restricted to that browser.
const EnvCobrowseBrowser = "CITADEL_COBROWSE_BROWSER"

// BrowserInfo identifies the browser a runner found.
type BrowserInfo struct {
	// Path is the absolute executable path (or a PATH-resolved command name).
	Path string `json:"path"`
	// Kind is "chrome", "edge" or "chromium".
	Kind string `json:"kind"`
}

// ErrNoBrowser reports that no supported browser was found. The wrapped message
// lists the places that were searched.
var ErrNoBrowser = errors.New("no supported browser found")

// ErrBrowserAutomationBlocked reports a browser that started but never opened
// its automation (remote debugging) endpoint while still running. On a managed
// machine this is almost always an organization policy that disables remote
// debugging.
var ErrBrowserAutomationBlocked = errors.New("this browser's organization policy blocks automation")

// browserRunner is the per-OS half of a co-browse session.
type browserRunner interface {
	// Name is a short identifier for status and doctor output.
	Name() string
	// Discover returns the browser this runner would launch, or a typed error
	// (ErrNoBrowser) naming what was searched.
	Discover() (BrowserInfo, error)
	// PrepareBaseDir is called before every launch with the manager's session
	// base dir. A runner that requires a trusted, private parent fails closed
	// here; the Linux runner keeps its historical behavior (no check at launch).
	PrepareBaseDir(baseDir string) error
	// Launch starts one isolated browser with profileDir and blocks until its CDP
	// endpoint is ready.
	Launch(profileDir, startURL string, lo LaunchOptions) (*cobrowseProc, error)
	// SweepOrphans reclaims session dirs (and, where the OS lets it be done
	// safely, processes) left behind by an owner process that no longer exists.
	SweepOrphans(baseDir string)
}

// LaunchOptions are per-manager browser launch settings.
type LaunchOptions struct {
	DownloadDeny bool
	// EgressGuard is local mode's already-running public-only proxy. The
	// manager verifies a browser canary through it before the first page.
	// The local owner retains custody of the proxy across sessions.
	EgressGuard *browserurl.EgressGuard
	// ProxyServer, when set, sends every browser connection (loopback
	// included, and no direct WebRTC UDP) through this HTTP proxy, so a
	// destination policy is enforced where the browser connects, not only on
	// the URL the agent asked for. Local mode sets it (aceteam#13503).
	ProxyServer string
	// Quiet turns off the browser's own background networking and component
	// updates, so a session only makes the connections its pages need.
	Quiet bool
	// Detach asks for the browser and Xvfb to run in their own systemd scopes so
	// they outlive a service restart. Only the node-wide manager of the managed
	// worker sets it; everything else launches directly.
	Detach bool
	// UseContainer is the manager's per-launch decision (made before it lays out
	// the session dir) to run this session in a container. Only the node-wide
	// manager sets it; local mode keeps the user's own host browser.
	UseContainer bool
	// Pipe drives the browser over a private pipe instead of a loopback TCP
	// port any local process could attach to (citadel-cli#2597). The manager
	// sets it for every saved-profile session where profilePipeRequired holds.
	// A runner that cannot honor it refuses the launch.
	Pipe bool
	// NoExternalProtocols keeps the browser from starting another program for
	// a link or script to an external protocol (cobrowse_external_protocol.go).
	// Effect-guard sessions set it. A runner that does not report honoring it
	// fails the launch.
	NoExternalProtocols bool
}

// devToolsActivePortFile is where a browser launched with
// --remote-debugging-port=0 writes its chosen port and browser id.
const devToolsActivePortFile = "DevToolsActivePort"

// errCDPImpostor reports a debug endpoint whose browser id does not match the
// one our browser wrote to its own profile dir.
var errCDPImpostor = errors.New("debug endpoint is not the browser this session launched")

// parseDevToolsActivePort reads "<port>\n/devtools/browser/<id>\n".
func parseDevToolsActivePort(data []byte) (int, string, error) {
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) < 2 {
		return 0, "", errors.New("incomplete DevToolsActivePort")
	}
	port, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	if err != nil || port <= 0 || port > 65535 {
		return 0, "", fmt.Errorf("bad DevToolsActivePort port %q", lines[0])
	}
	path := strings.TrimSpace(lines[1])
	const prefix = "/devtools/browser/"
	if !strings.HasPrefix(path, prefix) || len(path) == len(prefix) {
		return 0, "", fmt.Errorf("bad DevToolsActivePort path %q", path)
	}
	return port, strings.TrimPrefix(path, prefix), nil
}

// waitForDevToolsActivePort waits for the browser to report its debug port.
func waitForDevToolsActivePort(profileDir string, timeout time.Duration, exited <-chan struct{}) (int, string, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error = errors.New("DevToolsActivePort not written")
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(filepath.Join(profileDir, devToolsActivePortFile)); err == nil {
			port, id, perr := parseDevToolsActivePort(data)
			if perr == nil {
				return port, id, nil
			}
			lastErr = perr
		}
		select {
		case <-exited:
			return 0, "", fmt.Errorf("browser exited before reporting its debug port: %v", lastErr)
		case <-time.After(150 * time.Millisecond):
		}
	}
	return 0, "", lastErr
}

// verifyCDPBrowserID checks the endpoint on port is the browser whose id was
// read from its own profile dir.
func verifyCDPBrowserID(port int, browserID string) error {
	if browserID == "" {
		return errCDPImpostor
	}
	got, err := fetchCDPBrowserID(port)
	if err != nil {
		return err
	}
	if got != browserID {
		return errCDPImpostor
	}
	return nil
}

// fetchCDPBrowserID reads the browser id the loopback endpoint on port reports
// (bounded client, no redirects).
func fetchCDPBrowserID(port int) (string, error) {
	ws, err := fetchCDPBrowserWS(port)
	if err != nil {
		return "", err
	}
	const marker = "/devtools/browser/"
	i := strings.LastIndex(ws, marker)
	if i < 0 || i+len(marker) == len(ws) {
		return "", errors.New("endpoint reports no browser id")
	}
	return ws[i+len(marker):], nil
}

// fetchCDPBrowserWS reads the browser-level WebSocket URL the loopback endpoint
// on port reports (bounded client, no redirects).
func fetchCDPBrowserWS(port int) (string, error) {
	return fetchCDPBrowserWSContext(context.Background(), port)
}

// fetchCDPBrowserWSContext is fetchCDPBrowserWS bounded by ctx as well as the
// client timeout.
func fetchCDPBrowserWSContext(ctx context.Context, port int) (string, error) {
	// The id is identity evidence: never follow a redirect to another origin.
	client := *cdpHTTPClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/json/version", port), nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return "", fmt.Errorf("endpoint answered %s", resp.Status)
	}
	defer resp.Body.Close()
	var v struct {
		WS string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&v); err != nil {
		return "", err
	}
	// A containerized browser advertises its container-internal port; the
	// loopback endpoint we probed is the one that is reachable. Host browsers
	// already advertise exactly this authority, so the rewrite is a no-op there.
	if rewritten, rerr := rewriteLoopbackWSPort(v.WS, port); rerr == nil {
		return rewritten, nil
	}
	return v.WS, nil
}

// activeBrowserRunner is the runner for this OS. A package var so tests can
// substitute one; production sets it in cobrowse_runner_{windows,other}.go.
var activeBrowserRunner browserRunner = browserSelector

// browserSelector fronts the host runner and, once ConfigureBrowserRuntime has
// run, the container runner.
var browserSelector = &selectingRunner{host: newDefaultBrowserRunner()}

// DiscoverCobrowseBrowser reports the browser co-browse sessions would launch on
// this machine, without launching it.
func DiscoverCobrowseBrowser() (BrowserInfo, error) { return activeBrowserRunner.Discover() }

// CobrowseRunnerName reports which runner this OS uses ("xvfb" or "headless").
func CobrowseRunnerName() string { return activeBrowserRunner.Name() }

// browserKindForPath classifies an executable path by its base name.
func browserKindForPath(path string) string {
	base := lowerBase(path)
	switch base {
	case "msedge.exe", "msedge", "microsoft-edge", "microsoft-edge-stable":
		return "edge"
	case "chrome.exe", "chrome", "google-chrome", "google-chrome-stable":
		return "chrome"
	default:
		return "chromium"
	}
}

// lowerBase returns the lower-cased final path element, accepting either
// separator so Windows-style paths classify correctly on any host.
func lowerBase(path string) string {
	end := len(path)
	start := 0
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '\\' || path[i] == '/' {
			start = i + 1
			break
		}
	}
	b := []byte(path[start:end])
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

// xvfbRunner is the historical Linux co-browse launcher: headed Chromium on a
// dedicated managed Xvfb display. It is a thin wrapper so the Linux path keeps
// exactly its pre-interface behavior.
type xvfbRunner struct{}

func (xvfbRunner) Name() string { return "xvfb" }

func (xvfbRunner) Discover() (BrowserInfo, error) { return findXvfbCobrowseBrowser() }

// findXvfbCobrowseBrowser is the co-browse discovery for the Xvfb runner:
// discoverLinuxBrowser over the real environment, so EnvCobrowseBrowser wins
// and user-installed Chrome stable is preferred over Chromium.
func findXvfbCobrowseBrowser() (BrowserInfo, error) {
	return discoverLinuxBrowser(systemLinuxBrowserProbe())
}

// PrepareBaseDir is a no-op: on Linux the trust check runs in the sweep, which
// refuses to read pidfiles from an untrusted parent (unchanged behavior).
func (xvfbRunner) PrepareBaseDir(string) error { return nil }

func (xvfbRunner) Launch(profileDir, startURL string, lo LaunchOptions) (*cobrowseProc, error) {
	return launchXvfbCobrowseProc(profileDir, startURL, lo)
}

func (xvfbRunner) SweepOrphans(baseDir string) { sweepXvfbSessions(baseDir) }

// launchXvfbCobrowseProc is the real Linux browser launcher: a headless-by-default
// Chromium on a fresh dedicated Xvfb display with an isolated profile and CDP port.
// Mirrors MeetingBrowser.Start's teardown-on-partial-failure, but the profile is
// throwaway so a failed launch removal is handled by the caller.
func launchXvfbCobrowseProc(profileDir, startURL string, lo LaunchOptions) (*cobrowseProc, error) {
	if !lo.Detach || lo.Pipe {
		return launchXvfbAttempt(profileDir, startURL, lo, nil)
	}
	plan, reason := planCobrowseScope()
	if plan == nil {
		logScopeFailOpen(reason)
		return launchXvfbAttempt(profileDir, startURL, lo, nil)
	}
	proc, err := launchXvfbAttempt(profileDir, startURL, lo, plan)
	if err != nil {
		// Fail open like tmux: a scope the manager refuses must not cost the
		// session. Retry once as a direct child (it then dies with a restart).
		scopeBroken.Store(true)
		logScopeFailOpen("scoped launch failed: " + err.Error())
		return launchXvfbAttempt(profileDir, startURL, lo, nil)
	}
	return proc, nil
}

// launchXvfbAttempt starts one session, in transient scopes when plan is set.
func launchXvfbAttempt(profileDir, startURL string, lo LaunchOptions, plan *scopePlan) (*cobrowseProc, error) {
	info, err := findXvfbCobrowseBrowser()
	if err != nil {
		return nil, err
	}
	chrome := info.Path
	env := os.Environ()
	if lo.NoExternalProtocols {
		if chrome, err = externalProtocolBrowser(chrome); err != nil {
			return nil, err
		}
		if env, err = withExternalLaunchersBlocked(env, profileDir); err != nil {
			return nil, err
		}
	}

	var debugPort int
	var pipe *profilePipe
	if lo.Pipe {
		if chrome, err = pipeBrowserBinary(chrome); err != nil {
			return nil, err
		}
		if pipe, err = newProfilePipe(); err != nil {
			return nil, err
		}
		debugPort = pipe.broker.Handle()
	} else if debugPort, err = findFreeDebugPort(); err != nil {
		return nil, err
	}

	sessionID := filepath.Base(profileDir)
	if plan != nil && !sessionIDPattern.MatchString(sessionID) {
		plan = nil
	}
	var xvfbUnit, browserUnit string
	var wrapXvfb func([]string) []string
	if plan != nil {
		xvfbUnit, browserUnit = plan.unit(sessionID, "xvfb"), plan.unit(sessionID, "browser")
		wrapXvfb = func(a []string) []string { return plan.wrap(xvfbUnit, a) }
	}

	// startManagedXvfb serializes display allocation internally, so concurrent
	// launches never collide on one virtual display.
	xvfb, display, err := startManagedXvfbWrapped(xvfbResolution(), wrapXvfb)
	if err != nil {
		pipe.Close()
		return nil, err
	}

	// A managed Xvfb has no GPU, so force software rendering (matches the sibling
	// launchers). stealthEnabled() keeps parity with the other browser launches.
	args := buildXvfbChromeArgs(debugPort, profileDir, startURL, lo)

	argv := append([]string{chrome}, args...)
	if plan != nil {
		argv = plan.wrap(browserUnit, argv)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = withDisplay(env, display)
	cmd.Stdout = nil
	cmd.Stderr = nil
	if pipe != nil {
		cmd.ExtraFiles = pipe.child
	}
	err = cmd.Start()
	pipe.closeChild()
	if err != nil {
		pipe.Close()
		if xvfb.Process != nil {
			_ = xvfb.Process.Kill()
		}
		return nil, fmt.Errorf("launch browser: %w", err)
	}

	// Reap each child so a crash is observable (exited) and no zombie is left. stop
	// signals the kill and waits on these channels; it never calls Wait directly.
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		pipe.Close()
		close(exited)
	}()
	xvfbExited := make(chan struct{})
	go func() {
		_ = xvfb.Wait()
		close(xvfbExited)
	}()

	proc := &cobrowseProc{
		debugPort:  debugPort,
		closePipe:  pipe.Close,
		display:    display,
		browser:    browserKindForPath(chrome),
		browserPID: pidOf(cmd),
		xvfbPID:    pidOf(xvfb),
		exited:     exited,

		externalProtocolsBlocked: lo.NoExternalProtocols,
	}
	var bStart, xStart uint64
	if plan != nil {
		proc.browserScope, proc.xvfbScope, proc.scopeUser = browserUnit, xvfbUnit, plan.user
		bStart, _, _ = procIdentity(proc.browserPID)
		xStart, _, _ = procIdentity(proc.xvfbPID)
	}
	proc.stop = func() error {
		// Browser scope first, then Xvfb, each only while the recorded process
		// still lives in it; the handle kill below is the backstop.
		var serr error
		if plan != nil {
			if err := stopScope(plan.user, browserUnit, proc.browserPID, bStart); err != nil {
				serr = err
			}
			if err := stopScope(plan.user, xvfbUnit, proc.xvfbPID, xStart); err != nil && serr == nil {
				serr = err
			}
		}
		if err := stopBrowserProc(cmd, exited, xvfb, xvfbExited); err != nil {
			return err
		}
		return serr
	}

	if err := waitForCDPReady(debugPort, cobrowseCDPReadyTimeout()); err != nil {
		// Best-effort teardown so a browser that launched but never exposed CDP does
		// not leak a process or display.
		_ = proc.stop()
		return nil, fmt.Errorf("browser launched but CDP not ready: %w", err)
	}
	return proc, nil
}

// deheadlessUserAgent turns a headless browser's default user agent into the
// one the same browser sends in a normal window: new headless mode reports
// "HeadlessChrome/<v>" where a headed browser reports "Chrome/<v>". The rest
// (OS, Edge's "Edg/<v>" suffix, versions) is kept exactly, so nothing is
// hardcoded and the UA always matches the installed binary.
func deheadlessUserAgent(ua string) string {
	return strings.TrimSpace(strings.ReplaceAll(ua, "HeadlessChrome/", "Chrome/"))
}

// browserDefaultUserAgent reads the "User-Agent" field of a running browser's
// loopback /json/version endpoint.
func browserDefaultUserAgent(debugPort int) (string, error) {
	resp, err := cdpHTTPClient.Get(fmt.Sprintf("http://127.0.0.1:%d/json/version", debugPort))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("/json/version: %s", resp.Status)
	}
	var v struct {
		UserAgent string `json:"User-Agent"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&v); err != nil {
		return "", err
	}
	return v.UserAgent, nil
}

// browserProductVersion reads the "Browser" field of a running browser's
// loopback /json/version endpoint ("Chrome/131.0.6778.85") for session status.
func browserProductVersion(debugPort int) (string, error) {
	if debugPort <= 0 {
		return "", errors.New("no debug port")
	}
	client := *cdpHTTPClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/json/version", debugPort))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("/json/version: %s", resp.Status)
	}
	var v struct {
		Browser string `json:"Browser"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&v); err != nil {
		return "", err
	}
	out := cleanBrowserVersion(v.Browser)
	if out == "" {
		return "", errors.New("/json/version: no usable Browser field")
	}
	return out, nil
}

// maxBrowserVersionLen bounds the product string reported in status.
const maxBrowserVersionLen = 64

// cleanBrowserVersion keeps a browser product string only when it has the
// expected "Name/version" shape: letters, digits, spaces, '.', '_', '-' and one
// '/', at most maxBrowserVersionLen bytes. Anything else is dropped (""), so a
// hostile endpoint or a damaged record cannot put arbitrary text in status.
func cleanBrowserVersion(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > maxBrowserVersionLen || strings.Count(s, "/") != 1 {
		return ""
	}
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == ' ', c == '.', c == '_', c == '-', c == '/':
		default:
			return ""
		}
	}
	name, ver, _ := strings.Cut(s, "/")
	if strings.TrimSpace(name) == "" || ver == "" {
		return ""
	}
	return s
}

// removeAllRetry removes dir, retrying briefly. On Windows a just-terminated
// browser can hold profile files open for a moment after its process exits,
// which makes a single RemoveAll fail transiently.
func removeAllRetry(dir string, attempts int, delay time.Duration) error {
	var err error
	for i := 0; i < attempts; i++ {
		if err = os.RemoveAll(dir); err == nil {
			return nil
		}
		time.Sleep(delay)
	}
	return err
}

// cobrowseCDPReadyTimeout is the CDP-ready wait. The default is 20s; the
// real-browser CI tests raise it through CITADEL_COBROWSE_CDP_WAIT_SECONDS
// because shared runners start Chrome slowly.
func cobrowseCDPReadyTimeout() time.Duration {
	if v, err := strconv.Atoi(os.Getenv("CITADEL_COBROWSE_CDP_WAIT_SECONDS")); err == nil && v > 0 && v <= 300 {
		return time.Duration(v) * time.Second
	}
	return 20 * time.Second
}

// buildXvfbChromeArgs is the Chrome command line for the managed-Xvfb co-browse
// runner, shared by local mode and the remote `citadel work` path. A managed
// Xvfb has no GPU, so software rendering is forced; stealthEnabled() keeps
// parity with the other browser launches.
//
// passwordStoreBasic is load-bearing for first-load latency: without it Chrome
// waits on the desktop keyring over D-Bus at its first cookie-store use and
// stalls the first request for ~25s on a host with no unlocked keyring
// (citadel-cli#1694). Consequence: cookies in a profile are encrypted with
// Chromium's fixed basic key, so a local-mode saved login (#1647) created
// earlier on desktop Linux with a working keyring is not readable once and the
// user signs in again. The working dir is 0700 and the sealed blob is
// vault-encrypted either way.
func buildXvfbChromeArgs(debugPort int, profileDir, startURL string, lo LaunchOptions) []string {
	return buildChromeArgs(cobrowseLaunchOptions{
		debugPort:          debugPort,
		profileDir:         profileDir,
		startURL:           startURL,
		stealth:            stealthEnabled(),
		userAgent:          os.Getenv(EnvCobrowseUserAgent),
		softwareGL:         true,
		proxyServer:        lo.ProxyServer,
		quiet:              lo.Quiet,
		passwordStoreBasic: true,
		pipe:               lo.Pipe,
	})
}
