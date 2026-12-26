//go:build windows

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/cirunner"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"golang.org/x/sys/windows"
)

type hostWSL struct{}

func (hostWSL) Run(args ...string) (string, error) {
	command := exec.Command("wsl.exe", args...)
	command.Env = append(os.Environ(), "WSL_UTF8=1")
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil && stderr.Len() > 0 {
		err = fmt.Errorf("%w: %s", err, strings.TrimSpace(platform.DecodeWindowsOutput(stderr.Bytes())))
	}
	return platform.DecodeWindowsOutput(output), err
}

func (hostWSL) AvailableDisk(path string) (uint64, error) {
	for {
		if _, err := os.Stat(path); err == nil {
			break
		}
		parent := filepath.Dir(path)
		if parent == path {
			break
		}
		path = parent
	}
	wide, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var free uint64
	if err := windows.GetDiskFreeSpaceEx(wide, &free, nil, nil); err != nil {
		return 0, err
	}
	return free, nil
}

func ciWSLInstallDir() (string, error) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", err
	}
	if u.User.Sid.String() == "S-1-5-18" {
		return "", fmt.Errorf("CI WSL2 provisioning under LocalSystem is not validated; use a dedicated user account")
	}
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		return "", fmt.Errorf("LOCALAPPDATA is required for per-user WSL2 provisioning")
	}
	return filepath.Join(base, "Citadel", "CI", "wsl2"), nil
}

// ciWSLImageDir holds the retained signed image the distro is re-imported
// from. It is beside, never inside, the import directory.
func ciWSLImageDir() (string, error) {
	dir, err := ciWSLInstallDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(dir), "image"), nil
}

const ciWSLProvisionCommand = "citadel ci-runner provision --rootfs <signed-tar> --checksums <checksums.txt> --signature <checksums.txt.sig> --release-tag <tag>"

var (
	ciWSLHostOnce sync.Once
	ciWSLHostVal  *cirunner.WSLHost
	ciWSLHostErr  error
)

// ciWSLHost is the worker's one owner of the CI distro lifecycle, so the
// supervisor it launched is known to every caller in this process.
func ciWSLHost() (*cirunner.WSLHost, error) {
	ciWSLHostOnce.Do(func() {
		install, err := ciWSLInstallDir()
		if err != nil {
			ciWSLHostErr = err
			return
		}
		image, err := ciWSLImageDir()
		if err != nil {
			ciWSLHostErr = err
			return
		}
		ciWSLHostVal = &cirunner.WSLHost{
			Runner: hostWSL{}, InstallDir: install, ImageDir: image,
			StartSupervisor: startCIWSLSupervisor, MinRestart: 2 * time.Minute,
			Egress: refreshCIWSLEgress,
		}
	})
	return ciWSLHostVal, ciWSLHostErr
}

// ciWSLSupervisorArgs runs the supervisor inside the distro as its root. The
// signed rootfs carries the accounts the Linux provision step creates, so the
// supervisor runs exactly as on a Linux node; its only handoff peer is root
// through the rpc-stdin bridge.
func ciWSLSupervisorArgs() []string {
	return []string{"-d", cirunner.CIDistro, "-u", "root", "--exec", "/usr/local/bin/citadel", "ci-runner", "serve"}
}

type ciWSLSupervisorProc struct {
	job  windows.Handle
	done chan struct{}
	once sync.Once
}

func (p *ciWSLSupervisorProc) Alive() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

func (p *ciWSLSupervisorProc) Stop() {
	p.once.Do(func() {
		_ = windows.TerminateJobObject(p.job, 1)
		select {
		case <-p.done:
		case <-time.After(5 * time.Second):
		}
		_ = windows.CloseHandle(p.job)
	})
}

// startCIWSLSupervisor launches the supervisor in a kill-on-close job, so the
// launcher dies with the worker. Its output is discarded: it can carry job
// names, and the supervisor's own status is read over the handoff.
func startCIWSLSupervisor() (cirunner.WSLSupervisor, error) {
	command := exec.Command("wsl.exe", ciWSLSupervisorArgs()...)
	command.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	command.Stdin = nil
	command.Stdout = io.Discard
	command.Stderr = io.Discard
	job, err := platform.StartInKillOnCloseJob(command)
	if err != nil {
		return nil, err
	}
	p := &ciWSLSupervisorProc{job: job, done: make(chan struct{})}
	go func() {
		_ = command.Wait()
		close(p.done)
	}()
	return p, nil
}

// refreshCIWSLEgress imports the host's current on-link IPv4 and IPv6
// prefixes into the distro's nftables rules and runs the confinement probe as
// the CI account. It never reads or writes .wslconfig.
func refreshCIWSLEgress() error {
	return cirunner.RefreshHostWSLEgress(hostWSL{}, ciRunnerAccount)
}

// ciSupervisorClient refreshes the guest egress rules before every arm and
// refuses the arm when that or the confinement probe fails.
func ciSupervisorClient() cirunner.SupervisorClient {
	return cirunner.EgressGuardedClient{Client: cirunner.SocketClient{Path: ciHandoffSocket}, Refresh: refreshCIWSLEgress}
}

func setCIHostOnLink(string) error { return cirunner.ErrUnsupportedPlatform }

// ciRuntimeHooks gives the controller the distro lifecycle: a fresh import on
// supervisor start, failed reset and disable, and unregister on removal.
func ciRuntimeHooks() (func(context.Context, string) error, func(context.Context) error) {
	h, err := ciWSLHost()
	if err != nil {
		return nil, nil
	}
	return h.Reimage, h.Remove
}

func ciProvisionState() cirunner.ProvisionState {
	command := ciWSLProvisionCommand
	dir, err := ciWSLInstallDir()
	if err != nil {
		return cirunner.ProvisionState{Status: cirunner.ProvisionUnsupported, Detail: err.Error()}
	}
	h, err := ciWSLHost()
	if err != nil {
		return cirunner.ProvisionState{Status: cirunner.ProvisionUnsupported, Detail: err.Error()}
	}
	if st, done := h.HostState(command); done {
		return st
	}
	if _, err := exec.LookPath("wsl.exe"); err != nil {
		return cirunner.ProvisionState{Status: cirunner.ProvisionMissing, Command: command, Detail: "WSL2 is missing; install WSL2 and reboot"}
	}
	list, err := (hostWSL{}).Run("--list", "--verbose")
	if err != nil && strings.TrimSpace(list) == "" {
		return cirunner.ProvisionState{Status: cirunner.ProvisionMissing, Command: command, Detail: "WSL2 is unavailable; install WSL2 and reboot"}
	}
	distros, err := cirunner.WSLDistributions(list)
	if err != nil || distros[cirunner.CIDistro] != "2" {
		return cirunner.ProvisionState{Status: cirunner.ProvisionMissing, Command: command, Detail: "the dedicated CI WSL2 distro is missing"}
	}
	if err := cirunner.OwnsWSLDistro(hostWSL{}, dir); err != nil {
		return cirunner.ProvisionState{Status: cirunner.ProvisionMissing, Command: command, Detail: "the CI WSL2 distro is not owned by this installation"}
	}
	conf, err := (hostWSL{}).Run("-d", cirunner.CIDistro, "-u", "root", "--exec", "cat", "/etc/wsl.conf")
	if err != nil || !cirunner.HardenedWSLConf(conf) {
		return cirunner.ProvisionState{Status: cirunner.ProvisionMissing, Command: command, Detail: "the CI WSL2 distro is not hardened"}
	}
	return cirunner.ProvisionState{Status: cirunner.ProvisionReady}
}

func provisionCIRunner(opts ciProvisionOptions) error {
	dir, err := ciWSLInstallDir()
	if err != nil {
		return err
	}
	if _, err := exec.LookPath("wsl.exe"); err != nil {
		return fmt.Errorf("install WSL2 and reboot before provisioning: %w", err)
	}
	p := cirunner.WSLProvision{Rootfs: opts.Rootfs, Checksums: opts.Checksums, Signature: opts.Signature, ReleaseTag: opts.ReleaseTag, InstallDir: dir}
	if err := cirunner.ProvisionWSL(hostWSL{}, p); err != nil {
		return err
	}
	// Prove the host's LAN can be confined in this distro now, not first at
	// the worker's next start. A distro that cannot be confined is removed.
	if err := refreshCIWSLEgress(); err != nil {
		return errors.Join(fmt.Errorf("the CI distro could not be confined: %w", err), cirunner.UnprovisionWSL(hostWSL{}, dir))
	}
	// Keep the signed release files: the worker re-imports from them at every
	// supervisor start, failed reset and disable.
	h, err := ciWSLHost()
	if err != nil {
		return err
	}
	if err := h.RetainImage(p); err != nil {
		return fmt.Errorf("the CI distro was imported, but its image could not be kept for re-imports: %w", err)
	}
	return nil
}

func unprovisionCIRunner() error {
	dir, err := ciWSLInstallDir()
	if err != nil {
		return err
	}
	if err := cirunner.UnprovisionWSL(hostWSL{}, dir); err != nil {
		return err
	}
	h, err := ciWSLHost()
	if err != nil {
		return err
	}
	return h.ForgetImage()
}

func serveCIRunner(ciServeOptions) error { return cirunner.ErrUnsupportedPlatform }
func applyCIFirewall(string) error       { return cirunner.ErrUnsupportedPlatform }
