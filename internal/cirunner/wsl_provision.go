package cirunner

import (
	"archive/tar"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/releasesig"
)

const CIDistro = "citadel-ci"
const wslOwnerFile = ".citadel-ci-owner"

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
	_, size, cleanup, err := stageVerifiedWSLRootfs(p)
	if cleanup != nil {
		defer cleanup()
	}
	return size, err
}

// stageVerifiedWSLRootfs copies and hashes from one open source descriptor.
// WSL imports only the private copy, so a changed source path cannot change
// the archive after verification.
func stageVerifiedWSLRootfs(p WSLProvision) (string, int64, func(), error) {
	if p.Rootfs == "" || p.Checksums == "" || p.Signature == "" || !releasesig.ValidTag(p.ReleaseTag) {
		return "", 0, nil, fmt.Errorf("provide --rootfs, --checksums, --signature and a valid --release-tag")
	}
	sums, err := readBoundedWSLFile(p.Checksums, releasesig.MaxChecksumsFileSize)
	if err != nil {
		return "", 0, nil, err
	}
	sig, err := readBoundedWSLFile(p.Signature, releasesig.MaxSignatureFileSize)
	if err != nil {
		return "", 0, nil, err
	}
	if _, err := releasesig.Verify(sums, sig); err != nil {
		return "", 0, nil, fmt.Errorf("rootfs release signature: %w", err)
	}
	digests, err := releasesig.ParseChecksums(sums, p.ReleaseTag)
	if err != nil {
		return "", 0, nil, err
	}
	name := filepath.Base(p.Rootfs)
	if name != "citadel_"+p.ReleaseTag+"_wsl2_amd64.tar" {
		return "", 0, nil, fmt.Errorf("rootfs must be the WSL2 amd64 asset for %s", p.ReleaseTag)
	}
	want, ok := digests[name]
	if !ok {
		return "", 0, nil, fmt.Errorf("signed checksums do not list %s", name)
	}
	return copyCheckedWSLRootfs(p.Rootfs, name, want)
}

func copyCheckedWSLRootfs(source, name, want string) (string, int64, func(), error) {
	f, err := os.Open(source)
	if err != nil {
		return "", 0, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", 0, nil, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		return "", 0, nil, fmt.Errorf("rootfs must be a nonempty regular file")
	}
	dir, err := os.MkdirTemp("", "citadel-wsl-rootfs-")
	if err != nil {
		return "", 0, nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	staged := filepath.Join(dir, name)
	out, err := os.OpenFile(staged, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		cleanup()
		return "", 0, nil, err
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(out, h), f)
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil || n != info.Size() {
		cleanup()
		return "", 0, nil, fmt.Errorf("copy verified rootfs: copy=%v close=%v size=%d want=%d", copyErr, closeErr, n, info.Size())
	}
	if hex.EncodeToString(h.Sum(nil)) != want {
		cleanup()
		return "", 0, nil, fmt.Errorf("rootfs SHA-256 does not match signed release")
	}
	return staged, n, cleanup, nil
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
	// Ambiguous input must not make a bootable distro look hardened.
	if strings.ContainsRune(text, '\ufeff') || strings.ContainsRune(text, '\x00') {
		return false
	}
	section := ""
	seen := map[string]bool{}
	sections := map[string]bool{}
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.ContainsAny(line, "#;") {
			return false
		}
		if strings.HasPrefix(line, "[") {
			if !strings.HasSuffix(line, "]") || strings.Count(line, "[") != 1 || strings.Count(line, "]") != 1 {
				return false
			}
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			if (section != "automount" && section != "interop") || sections[section] {
				return false
			}
			sections[section] = true
			continue
		}
		if section == "" || strings.ContainsAny(line, "[]") {
			return false
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			return false
		}
		key := section + "." + strings.ToLower(strings.TrimSpace(parts[0]))
		if key != "automount.enabled" && key != "interop.enabled" && key != "interop.appendwindowspath" {
			return false
		}
		if _, duplicate := seen[key]; duplicate {
			return false
		}
		seen[key] = strings.EqualFold(strings.TrimSpace(parts[1]), "false")
	}
	return seen["automount.enabled"] && seen["interop.enabled"] && seen["interop.appendwindowspath"]
}

func HardenedWSLConf(text string) bool { return hardenedWSLConf(text) }

// verifyStagedWSLConf checks the signed archive before WSL can boot it.
func verifyStagedWSLConf(archivePath string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	r := tar.NewReader(f)
	found := false
	for {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read WSL2 rootfs archive: %w", err)
		}
		name := path.Clean(h.Name)
		if path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
			return fmt.Errorf("rootfs contains an unsafe archive path")
		}
		if name == "etc" && (h.Typeflag == tar.TypeSymlink || h.Typeflag == tar.TypeLink) {
			return fmt.Errorf("rootfs /etc must not be a link")
		}
		if name != "etc/wsl.conf" {
			continue
		}
		if found || (h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeRegA) || h.Size <= 0 || h.Size > 64<<10 {
			return fmt.Errorf("rootfs must contain one regular /etc/wsl.conf")
		}
		conf, err := io.ReadAll(io.LimitReader(r, 64<<10))
		if err != nil || int64(len(conf)) != h.Size || !hardenedWSLConf(string(conf)) {
			return fmt.Errorf("rootfs must disable automount, interop, Windows PATH and boot commands")
		}
		found = true
	}
	if !found {
		return fmt.Errorf("rootfs is missing /etc/wsl.conf")
	}
	return nil
}

// ProvisionWSL imports only the dedicated distro. A bad import is removed.
func ProvisionWSL(r WSLRunner, p WSLProvision) error {
	if p.InstallDir == "" {
		return fmt.Errorf("WSL install directory is required")
	}
	staged, size, cleanup, err := stageVerifiedWSLRootfs(p)
	if err != nil {
		return err
	}
	defer cleanup()
	p.Rootfs = staged
	return provisionVerifiedWSL(r, p, size)
}

func provisionVerifiedWSL(r WSLRunner, p WSLProvision, size int64) (retErr error) {
	if p.Rootfs != "" {
		if err := verifyStagedWSLConf(p.Rootfs); err != nil {
			return err
		}
	}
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
	if _, err := os.Lstat(filepath.Join(p.InstallDir, wslOwnerFile)); err == nil {
		return fmt.Errorf("existing WSL2 ownership marker; refusing to replace it")
	} else if !os.IsNotExist(err) {
		return err
	}
	token := make([]byte, 32)
	if _, err := rand.Read(token); err != nil {
		return err
	}
	owner := hex.EncodeToString(token)
	if out, err := r.Run("--import", CIDistro, p.InstallDir, p.Rootfs, "--version", "2"); err != nil {
		return fmt.Errorf("WSL2 import failed: %w: %s", err, out)
	}
	valid := false
	defer func() {
		if valid {
			return
		}
		_, terminateErr := r.Run("--terminate", CIDistro)
		_, unregisterErr := r.Run("--unregister", CIDistro)
		if unregisterErr == nil {
			if err := os.Remove(filepath.Join(p.InstallDir, wslOwnerFile)); err != nil && !os.IsNotExist(err) {
				unregisterErr = fmt.Errorf("remove ownership marker: %w", err)
			}
		}
		retErr = errors.Join(retErr, terminateErr, unregisterErr)
	}()
	// Bind removal to this import. A reserved distro name alone is insufficient
	// proof of ownership because a user may already have a distro by that name.
	if _, err := r.Run("-d", CIDistro, "-u", "root", "--exec", "sh", "-c", "umask 077; printf '%s' '"+owner+"' > /etc/citadel-ci-owner"); err != nil {
		return fmt.Errorf("record WSL2 distro ownership: %w", err)
	}
	marker, err := os.OpenFile(filepath.Join(p.InstallDir, wslOwnerFile), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("record WSL2 host ownership: %w", err)
	}
	if _, err := marker.WriteString(owner); err != nil {
		_ = marker.Close()
		return fmt.Errorf("record WSL2 host ownership: %w", err)
	}
	if err := marker.Close(); err != nil {
		return fmt.Errorf("record WSL2 host ownership: %w", err)
	}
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

// OwnsWSLDistro checks both sides of the random per-import ownership marker.
func OwnsWSLDistro(r WSLRunner, installDir string) error {
	marker, err := os.ReadFile(filepath.Join(installDir, wslOwnerFile))
	if err != nil || len(marker) != 64 {
		return fmt.Errorf("cannot prove ownership of %s", CIDistro)
	}
	if _, err := hex.DecodeString(string(marker)); err != nil {
		return fmt.Errorf("invalid WSL2 ownership marker: %w", err)
	}
	remote, err := r.Run("-d", CIDistro, "-u", "root", "--exec", "cat", "/etc/citadel-ci-owner")
	if err != nil || strings.TrimSpace(remote) != string(marker) {
		return fmt.Errorf("cannot prove ownership of %s", CIDistro)
	}
	return nil
}

func UnprovisionWSL(r WSLRunner, installDir string) error {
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
	if err := OwnsWSLDistro(r, installDir); err != nil {
		return err
	}
	if _, err := r.Run("--terminate", CIDistro); err != nil {
		return err
	}
	_, err = r.Run("--unregister", CIDistro)
	if err == nil {
		_ = os.Remove(filepath.Join(installDir, wslOwnerFile))
	}
	return err
}
