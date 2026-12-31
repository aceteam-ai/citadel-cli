// cmd/local_doctor.go
//
// `citadel local doctor`: one line per local-mode prerequisite, each with a fix
// (aceteam#13503 S6, design section 6). It makes no network calls.
package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/catrust"
	"github.com/aceteam-ai/citadel-cli/internal/cdppipe"
	"github.com/aceteam-ai/citadel-cli/internal/cobrowseprofile"
	"github.com/aceteam-ai/citadel-cli/internal/localaudit"
	"github.com/aceteam-ai/citadel-cli/internal/localcobrowse"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/update"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

type localDoctorDeps struct {
	goos     string
	runner   string
	discover func() (platform.BrowserInfo, error)
	// launchTest returns the launched browser's kind and its /json/version
	// "Browser" string (e.g. "HeadlessChrome/131.0.0.0").
	launchTest func() (kind, version string, err error)
	bindTest   func() error
	vault      func() (bool, error)
	owner      func() error
	audit      func() (localaudit.VerifyResult, error)
	uploads    func() localcobrowse.UploadStatus
	// binaryOwner reports who owns the running executable and who is running
	// it. Nil means not checked (non-Windows).
	binaryOwner func() (update.OwnerInfo, string, error)
	harnesses   []harnessConfigStatus
	// userWorker reports the per-user background worker (citadel-cli#1867 C3).
	// Nil means not checked (non-Windows). It must only read state.
	userWorker func() userWorkerState
	// server reports the control plane this PC enrolls with, and whether it
	// came from a saved enrollment (citadel-cli#1912). Nil means not checked.
	// It must only read local state.
	server func() (url string, saved bool, err error)
	// setupPage omits the CLI's --server advice from the setup page. Its
	// enrollment path does not yet use that selector.
	setupPage bool
	// exe is how fix lines refer to citadel (the full path, quoted if needed).
	exe string
}

func realLocalDoctorDeps(skipLaunch bool) localDoctorDeps {
	// Saved logins have their own per-user passphrase vault in the local
	// state dir, separate from the node master PIN (aceteam#13503 S7).
	stateDir := localStateDir()
	env := systemHarnessEnv()
	d := localDoctorDeps{
		goos:     runtime.GOOS,
		runner:   platform.CobrowseRunnerName(),
		discover: platform.DiscoverCobrowseBrowser,
		bindTest: func() error {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return err
			}
			return ln.Close()
		},
		vault: func() (bool, error) {
			st, err := cobrowseprofile.NewStore(stateDir).State()
			return st.Configured, err
		},
		owner: func() error {
			o, err := localcobrowse.AcquireOwner(stateDir)
			if err != nil {
				return err
			}
			o.Release()
			return nil
		},
		audit: func() (localaudit.VerifyResult, error) {
			return localaudit.Verify(filepath.Join(stateDir, localaudit.DirName))
		},
		uploads: localcobrowse.NewUploadSettings(stateDir, os.Getenv("CITADEL_LOCAL_UPLOADS")).Status,
		server:  localDoctorServer,
		exe:     "citadel",
	}
	if exe, err := citadelExecutable(); err == nil {
		env.runningExe = exe
		d.exe = quoteExe(exe)
		if runtime.GOOS == "windows" {
			d.binaryOwner = func() (update.OwnerInfo, string, error) {
				info, err := update.ExecutableOwnership(exe)
				return info, exe, err
			}
			d.userWorker = func() userWorkerState { return readUserWorkerState(exe, network.GetNodeConfigDir()) }
		}
		if runtime.GOOS == "darwin" {
			// The worker is a LaunchAgent (citadel-cli#1903 M3).
			d.userWorker = func() userWorkerState { return readUserWorkerState(exe, network.GetNodeConfigDir()) }
		}
	}
	d.harnesses = detectHarnessConfigs(env)
	if !skipLaunch {
		d.launchTest = func() (string, string, error) {
			m := platform.NewCobrowseSessionManager(platform.DefaultCobrowseSessionsBaseDir(), 1)
			m.EnableLocalMode() // launch the way a real local session does
			m.SetLaunchOptions(platform.LaunchOptions{Quiet: true})
			st, err := m.StartSession("about:blank")
			if err != nil {
				return "", "", err
			}
			version := cdpBrowserVersion(st.DebugPort)
			return st.Browser, version, m.Stop(st.ID)
		}
	}
	return d
}

var localDoctorSkipLaunch bool

var localDoctorCmd = &cobra.Command{
	Use:   "doctor",
	Short: "Check that local co-browse can run on this computer",
	Long: `Checks each local-mode prerequisite and prints a fix for anything missing:
the browser Citadel will use, a hidden (headless) test launch, the local viewer
port, the passphrase vault, other agent apps, the audit log, and which agent
app configs already point at citadel. It makes no network calls.`,
	Args: cobra.NoArgs,
	// A failed check is a result, not a usage mistake: print the results and
	// the fix, never the flag help.
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runLocalDoctor(realLocalDoctorDeps(localDoctorSkipLaunch), cmd.OutOrStdout())
	},
}

func init() {
	localDoctorCmd.Flags().BoolVar(&localDoctorSkipLaunch, "no-launch", false, "skip the test browser launch")
	localCmd.AddCommand(localDoctorCmd)
}

var errLocalDoctorFailed = errors.New("local mode is not ready; see the lines marked FAIL above")

// localDoctorCheck is one doctor line. Status is "ok", "note" or "FAIL".
type localDoctorCheck struct {
	Status string `json:"status"`
	What   string `json:"what"`
	Detail string `json:"detail"`
	// Display is safe page copy for the Server line only. Other raw details
	// can contain local paths and must remain in the copied report.
	Display string `json:"display,omitempty"`
	// Reason is a code the setup page has its own copy for; the command does
	// not print it.
	Reason string `json:"reason,omitempty"`
}

func runLocalDoctor(d localDoctorDeps, out io.Writer) error {
	checks, failed := collectLocalDoctor(d)
	for _, c := range checks {
		fmt.Fprintf(out, "[%-4s] %-14s %s\n", c.Status, c.What, c.Detail)
	}
	if failed {
		return errLocalDoctorFailed
	}
	return nil
}

// collectLocalDoctor runs every check once and returns the lines. The command
// and the setup page both render these.
func collectLocalDoctor(d localDoctorDeps) (checks []localDoctorCheck, failed bool) {
	line := func(status, what, detail string) {
		checks = append(checks, localDoctorCheck{Status: status, What: what, Detail: detail})
	}
	ok := func(what, detail string) { line("ok", what, detail) }
	warn := func(what, detail string) { line("note", what, detail) }
	fail := func(what, detail string) { failed = true; line("FAIL", what, detail) }
	// because sets the reason code of the line just added.
	because := func(reason string) { checks[len(checks)-1].Reason = reason }
	if d.uploads != nil {
		st := d.uploads()
		st.Reason += " (this shell's environment; a running owner keeps its startup environment)"
		if st.Enabled {
			ok("Uploads", st.Reason)
		} else {
			warn("Uploads", st.Reason)
			because(reasonUploadsOff)
		}
		if st.Warning != "" {
			warn("Uploads env", st.Warning)
		}
	}

	info, err := d.discover()
	if err != nil {
		fail("Browser", err.Error())
	} else {
		ok("Browser", fmt.Sprintf("%s at %s", browserTitle(info.Kind), info.Path))
	}

	switch {
	case d.launchTest == nil:
		warn("Test launch", "skipped (--no-launch)")
	case err != nil:
		fail("Test launch", "skipped: no browser")
	default:
		if kind, version, lerr := d.launchTest(); lerr != nil {
			fix := "run `citadel local doctor` again; if it repeats, restart the computer"
			if errors.Is(lerr, platform.ErrBrowserAutomationBlocked) {
				fix = "use a personal (per-user) Chrome install or a computer without that policy"
			}
			if d.runner == "xvfb" {
				fix = "install Xvfb (e.g. apt-get install xvfb); a headless Linux runner is planned"
			}
			fail("Test launch", fmt.Sprintf("%v. Fix: %s", lerr, fix))
			if errors.Is(lerr, platform.ErrBrowserAutomationBlocked) {
				because(reasonPolicyBlocked)
			}
		} else if major := browserMajor(version); major > 0 && major < minHeadlessMajor {
			fail("Test launch", fmt.Sprintf("%s %s is too old for hidden sessions (needs %d or newer). Fix: update the browser (Edge: Settings, About Microsoft Edge)", browserTitle(kind), version, minHeadlessMajor))
		} else {
			v := version
			if v == "" {
				v = "version unknown"
			}
			ok("Test launch", fmt.Sprintf("%s (%s) started hidden (%s runner) and stopped cleanly", browserTitle(kind), v, d.runner))
		}
	}

	if err := d.bindTest(); err != nil {
		fail("Viewer port", fmt.Sprintf("cannot listen on 127.0.0.1 (%v). Fix: check security software that blocks local connections", err))
	} else {
		ok("Viewer port", "127.0.0.1 is available (the viewer never listens on your network)")
	}

	if set, err := d.vault(); err != nil {
		warn("Passphrase", fmt.Sprintf("vault state unreadable: %v", err))
	} else if set {
		ok("Passphrase", "a saved-logins passphrase is set")
	} else {
		ok("Passphrase", "not set; only needed to remember logins on this computer (the viewer asks when an agent first uses a saved profile)")
	}

	var oe *localcobrowse.OwnerError
	if err := d.owner(); errors.As(err, &oe) {
		warn("Agent apps", oe.Error())
	} else if err != nil {
		fail("Agent apps", fmt.Sprintf("cannot use the co-browse owner lock: %v. This account must be able to create and write that folder", err))
	} else {
		ok("Agent apps", "no other agent app is using co-browse right now")
	}

	if res, err := d.audit(); err != nil {
		fail("Audit log", fmt.Sprintf("check failed: %v. The log may have been edited; keep a copy and investigate", err))
	} else if res.Records == 0 {
		ok("Audit log", "empty (records appear once an agent uses co-browse)")
	} else {
		ok("Audit log", fmt.Sprintf("%d records, chain intact", res.Records))
	}

	if d.binaryOwner != nil {
		info, path, err := d.binaryOwner()
		switch {
		case err != nil:
			warn("Self-update", fmt.Sprintf("could not read the owner of %s: %v", path, err))
		case info.Matches():
			ok("Self-update", fmt.Sprintf("%s is owned by %s, so self-update can run", path, info.UserName))
		default:
			fail("Self-update", fmt.Sprintf("%s is owned by %s, not by you (%s), so self-update will be refused (this happens when the installer ran from an elevated PowerShell). Fix: from an elevated PowerShell run: icacls \"%s\" /setowner \"%s\"   (or re-run the installer)", path, info.OwnerName, info.UserName, path, info.UserName))
		}
	}

	pointed := 0
	for _, h := range d.harnesses {
		switch {
		case h.Points && h.Warning != "":
			pointed++
			warn("Harness", fmt.Sprintf("%s: %s %s. Fix: %s local config %s --write", h.Harness, h.Path, h.Warning, d.exe, h.Harness))
		case h.Points:
			pointed++
			ok("Harness", fmt.Sprintf("%s: %s runs %s local mcp", h.Harness, h.Path, h.Command))
		case h.Found:
			warn("Harness", fmt.Sprintf("%s: %s has no working citadel entry. Fix: %s local config %s --write", h.Harness, h.Path, d.exe, h.Harness))
		}
	}
	if pointed == 0 {
		warn("Harness", fmt.Sprintf("no agent app is configured yet. Fix: %s local config copilot (or claude-code, claude-desktop, codex, opencode)", d.exe))
	}

	if d.server != nil {
		switch url, saved, err := d.server(); {
		case err != nil:
			if d.setupPage && errors.Is(err, errSetupServerMismatch) {
				warn("Server", "Setup enrollment cannot use the selected server. Start setup with the compatibility auth-service setting.")
			} else {
				warn("Server", fmt.Sprintf("%v. Fix: run `%s whoami` to see the saved server, and name that one", err, d.exe))
			}
		default:
			detail := url + " (not enrolled yet)"
			if !d.setupPage {
				detail = url + " (not enrolled yet; --server chooses another AceTeam)"
			}
			if saved {
				detail = url + " (saved enrollment)"
			}
			ok("Server", detail)
			checks[len(checks)-1].Display = detail
		}
	}

	if d.userWorker != nil {
		uw := d.userWorker()
		first := len(checks)
		if uw.Agent != nil {
			agentChecks(uw, d.exe, ok, warn)
		} else {
			windowsWorkerChecks(uw, d.exe, ok, warn)
		}
		for i := first; i < len(checks); i++ {
			checks[i].Reason = workerCheckReason(checks[i].What, uw)
		}
	}

	ok("Network", "Local mode needs no account or telemetry. When update checks are on, Citadel checks for a signed release once a day while setup is open. It fetches model metadata and downloads models or pinned engines only when you ask. The co-browse browser connects only to public addresses through Citadel's local guard, with browser background updates off")

	return checks, failed
}

// localDoctorServer resolves the server the way the other commands do
// (explicit flag, environment, saved api_base_url or private-CA binding,
// default) from local state only. Local-mode commands skip the root pre-run
// that resolves it for every other command, so the doctor resolves it here.
func localDoctorServer() (string, bool, error) {
	return localDoctorServerWithState(getDeviceConfigFromFile(), nodeConfigDirFn(), network.ResolveControlURL())
}

func localDoctorServerWithState(cfg *DeviceConfig, nodeDir, nexus string) (string, bool, error) {
	saved := ""
	if cfg != nil {
		saved = strings.TrimSpace(cfg.APIBaseURL)
	}
	if saved == "" {
		var err error
		saved, err = catrust.AuthOriginForNexus(nodeDir, nexus)
		if err != nil {
			return "", false, err
		}
	}
	url, err := resolveServerSelection(rootServerSelection(saved))
	return url, saved != "" && err == nil, err
}

// rootServerSelection reads the root's persistent server flags, which every
// subcommand shares, so a caller without its own cobra command (the setup
// page) resolves the same selection the command line asked for.
func rootServerSelection(saved string) serverSelection {
	sel := serverSelection{
		Env: os.Getenv("CITADEL_SERVER"), LegacyEnv: os.Getenv("CITADEL_AUTH_HOST"), Saved: saved,
	}
	if rootPersistentFlags == nil {
		return sel
	}
	if f := rootPersistentFlags.Lookup("server"); f != nil {
		sel.Flag, sel.FlagSet = f.Value.String(), f.Changed
	}
	if f := rootPersistentFlags.Lookup("auth-service"); f != nil {
		sel.LegacyFlag, sel.LegacyFlagSet = f.Value.String(), f.Changed
	}
	return sel
}

// rootPersistentFlags is set in init: referring to rootCmd from a function
// that rootCmd itself reaches would be an initialization cycle.
var rootPersistentFlags *pflag.FlagSet

func init() { rootPersistentFlags = rootCmd.PersistentFlags() }

// minHeadlessMajor is the first Chromium release with --headless=new.
const minHeadlessMajor = platform.MinHeadlessBrowserMajor

// cdpBrowserVersion reads the "Browser" field of the loopback CDP
// /json/version endpoint, or "" if it cannot.
func cdpBrowserVersion(port int) string {
	if port <= 0 {
		return ""
	}
	c := &http.Client{Timeout: 3 * time.Second, Transport: cdppipe.Transport()}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/json/version", port))
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var v struct {
		Browser string `json:"Browser"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&v) != nil {
		return ""
	}
	return v.Browser
}

// browserMajor parses the major version from "Name/131.0.1.2", or 0.
func browserMajor(v string) int {
	i := strings.LastIndex(v, "/")
	if i < 0 {
		return 0
	}
	n, _ := strconv.Atoi(strings.SplitN(v[i+1:], ".", 2)[0])
	return n
}

func browserTitle(kind string) string {
	switch kind {
	case "edge":
		return "Microsoft Edge"
	case "chrome":
		return "Google Chrome"
	case "":
		return "Browser"
	default:
		return "Chromium"
	}
}
