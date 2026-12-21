package cirunner

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/releasesig"
)

const CIDistro = "citadel-ci"

// WSLRunner is the small host boundary used by provisioning and its tests.
type WSLRunner interface {
	Run(args ...string) (string, error)
	AvailableDisk(path string) (uint64, error)
}

type WSLProvision struct {
	Rootfs, Checksums, Signature, ReleaseTag, InstallDir string
}

// VerifyWSLRootfs binds the tarball to a release-tagged, signed checksums file.
func VerifyWSLRootfs(p WSLProvision) (int64, error) {
	if p.Rootfs == "" || p.Checksums == "" || p.Signature == "" || !releasesig.ValidTag(p.ReleaseTag) {
		return 0, fmt.Errorf("provide --rootfs, --checksums, --signature and a valid --release-tag")
	}
	sums, err := readBoundedWSLFile(p.Checksums, releasesig.MaxChecksumsFileSize)
	if err != nil {
		return 0, err
	}
	sig, err := readBoundedWSLFile(p.Signature, releasesig.MaxSignatureFileSize)
	if err != nil {
		return 0, err
	}
	if _, err := releasesig.Verify(sums, sig); err != nil {
		return 0, fmt.Errorf("rootfs release signature: %w", err)
	}
	digests, err := releasesig.ParseChecksums(sums, p.ReleaseTag)
	if err != nil {
		return 0, err
	}
	name := filepath.Base(p.Rootfs)
	if name != "citadel_"+p.ReleaseTag+"_wsl2_amd64.tar" {
		return 0, fmt.Errorf("rootfs must be the WSL2 amd64 asset for %s", p.ReleaseTag)
	}
	want, ok := digests[name]
	if !ok {
		return 0, fmt.Errorf("signed checksums do not list %s", name)
	}
	f, err := os.Open(p.Rootfs)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		return 0, fmt.Errorf("rootfs must be a nonempty regular file")
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return 0, err
	}
	if hex.EncodeToString(h.Sum(nil)) != want {
		return 0, fmt.Errorf("rootfs SHA-256 does not match signed release")
	}
	return info.Size(), nil
}

func readBoundedWSLFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("release metadata exceeds %d bytes", limit)
	}
	return b, nil
}

// WSLDistributions parses the version column, independent of localized state
// words. Unknown output fails closed instead of treating a WSL1 distro as WSL2.
func WSLDistributions(output string) (map[string]string, error) {
	out := map[string]string{}
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(strings.TrimSpace(strings.TrimPrefix(line, "*")))
		if len(fields) < 3 {
			continue
		}
		version := fields[len(fields)-1]
		if version != "1" && version != "2" {
			continue
		}
		out[fields[0]] = version
	}
	if len(out) == 0 && strings.Contains(output, CIDistro) {
		return nil, fmt.Errorf("cannot determine WSL distribution version")
	}
	return out, nil
}

func hardenedWSLConf(text string) bool {
	section := ""
	seen := map[string]bool{}
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(strings.SplitN(raw, "#", 2)[0])
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.Trim(line, "[]"))
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) == 2 {
			seen[section+"."+strings.ToLower(strings.TrimSpace(parts[0]))] = strings.EqualFold(strings.TrimSpace(parts[1]), "false")
		}
	}
	return seen["automount.enabled"] && seen["interop.enabled"] && seen["interop.appendwindowspath"]
}

func HardenedWSLConf(text string) bool { return hardenedWSLConf(text) }

// ProvisionWSL imports only the dedicated distro. A bad import is removed.
func ProvisionWSL(r WSLRunner, p WSLProvision) error {
	if p.InstallDir == "" {
		return fmt.Errorf("WSL install directory is required")
	}
	size, err := VerifyWSLRootfs(p)
	if err != nil {
		return err
	}
	return provisionVerifiedWSL(r, p, size)
}

func provisionVerifiedWSL(r WSLRunner, p WSLProvision, size int64) error {
	list, err := r.Run("--list", "--verbose")
	if err != nil && strings.TrimSpace(list) == "" {
		return fmt.Errorf("WSL2 unavailable; install WSL2 and reboot: %w", err)
	}
	distros, err := WSLDistributions(list)
	if err != nil {
		return err
	}
	if _, exists := distros[CIDistro]; exists {
		return fmt.Errorf("%s already exists; refusing to replace it", CIDistro)
	}
	if len(distros) > 0 {
		wsl2 := false
		for _, v := range distros {
			wsl2 = wsl2 || v == "2"
		}
		if !wsl2 {
			return fmt.Errorf("only WSL1 distributions found; enable WSL2 and reboot")
		}
	}
	free, err := r.AvailableDisk(p.InstallDir)
	if err != nil {
		return err
	}
	need := uint64(20 << 30)
	if uint64(size)*3 > need {
		need = uint64(size) * 3
	}
	if free < need {
		return fmt.Errorf("WSL2 provisioning needs at least %d GiB free", (need+(1<<30)-1)>>30)
	}
	if err := os.MkdirAll(p.InstallDir, 0700); err != nil {
		return err
	}
	if out, err := r.Run("--import", CIDistro, p.InstallDir, p.Rootfs, "--version", "2"); err != nil {
		_, _ = r.Run("--unregister", CIDistro)
		return fmt.Errorf("WSL2 import failed: %w: %s", err, out)
	}
	valid := false
	defer func() {
		if !valid {
			_, _ = r.Run("--terminate", CIDistro)
			_, _ = r.Run("--unregister", CIDistro)
		}
	}()
	list, err = r.Run("--list", "--verbose")
	if err != nil {
		return err
	}
	distros, err = WSLDistributions(list)
	if err != nil || distros[CIDistro] != "2" {
		return fmt.Errorf("imported distribution is not verified as WSL2")
	}
	conf, err := r.Run("-d", CIDistro, "-u", "root", "--exec", "cat", "/etc/wsl.conf")
	if err != nil || !hardenedWSLConf(conf) {
		return fmt.Errorf("rootfs must disable automount, interop and Windows PATH in /etc/wsl.conf")
	}
	valid = true
	return nil
}

func UnprovisionWSL(r WSLRunner) error {
	list, err := r.Run("--list", "--verbose")
	if err != nil && strings.TrimSpace(list) == "" {
		return err
	}
	distros, err := WSLDistributions(list)
	if err != nil {
		return err
	}
	if _, exists := distros[CIDistro]; !exists {
		return nil
	}
	if _, err := r.Run("--terminate", CIDistro); err != nil {
		return err
	}
	_, err = r.Run("--unregister", CIDistro)
	return err
}
