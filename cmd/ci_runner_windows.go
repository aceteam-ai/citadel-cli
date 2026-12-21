//go:build windows

package cmd

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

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

func ciProvisionState() cirunner.ProvisionState {
	command := "citadel ci-runner provision --rootfs <signed-tar> --checksums <checksums.txt> --signature <checksums.txt.sig> --release-tag <tag>"
	dir, err := ciWSLInstallDir()
	if err != nil {
		return cirunner.ProvisionState{Status: cirunner.ProvisionUnsupported, Detail: err.Error()}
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
	return cirunner.ProvisionWSL(hostWSL{}, cirunner.WSLProvision{Rootfs: opts.Rootfs, Checksums: opts.Checksums, Signature: opts.Signature, ReleaseTag: opts.ReleaseTag, InstallDir: dir})
}

func unprovisionCIRunner() error {
	dir, err := ciWSLInstallDir()
	if err != nil {
		return err
	}
	return cirunner.UnprovisionWSL(hostWSL{}, dir)
}

func serveCIRunner(ciServeOptions) error { return cirunner.ErrUnsupportedPlatform }
func applyCIFirewall(string) error       { return cirunner.ErrUnsupportedPlatform }
