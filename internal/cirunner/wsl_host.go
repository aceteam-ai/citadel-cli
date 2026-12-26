package cirunner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/releasesig"
)

// The retained signed image a WSL2 runtime is re-imported from. The rootfs
// keeps its release file name, so a re-import verifies exactly what the first
// provision verified: signature, release tag and SHA-256.
const (
	wslImageTagFile       = "release-tag"
	wslImageChecksumsFile = "checksums.txt"
	wslImageSignatureFile = "checksums.txt.sig"
)

// WSLSupervisor is the host handle of the supervisor running in the distro.
type WSLSupervisor interface {
	Alive() bool
	Stop()
}

// WSLHost owns the lifecycle of the dedicated CI distro on a Windows worker:
// the in-distro reset after each job stays with the supervisor, and every
// heavier boundary (supervisor start, failed reset, disable) replaces the
// whole distro with a fresh import of the retained signed image. Removal
// unregisters the distro. It never touches any other distribution.
type WSLHost struct {
	Runner     WSLRunner
	InstallDir string
	ImageDir   string
	// StartSupervisor launches the supervisor inside the freshly imported
	// distro and returns its handle.
	StartSupervisor func() (WSLSupervisor, error)
	// Egress, when set, imports the host's on-link prefixes into the fresh
	// distro's firewall and proves confinement before the supervisor starts.
	// A failure leaves the supervisor down, so no slot is armed.
	Egress func() error
	// MinRestart refuses to relaunch a supervisor that exited sooner than
	// this after its start, so a crashing image backs off instead of being
	// re-imported every pass.
	MinRestart time.Duration
	Now        func() time.Time

	mu        sync.Mutex
	sup       WSLSupervisor
	startedAt time.Time
	provision func(WSLRunner, WSLProvision) error
}

func (h *WSLHost) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

// HasImage reports whether a signed image is retained for re-import.
func (h *WSLHost) HasImage() bool {
	_, err := h.image()
	return err == nil
}

// Owned reports whether this installation imported a distro that may still
// be registered. It reads a local file only, so it never starts wsl.exe.
func (h *WSLHost) Owned() bool {
	_, err := os.Lstat(filepath.Join(h.InstallDir, wslOwnerFile))
	return err == nil
}

// SupervisorAlive reports whether the supervisor this process started runs.
func (h *WSLHost) SupervisorAlive() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sup != nil && h.sup.Alive()
}

// HostState is the part of the provisioning state decided from local files
// and this process alone. done is false when the distro itself must still be
// checked through wsl.exe. A node that never provisioned is answered here, so
// a worker without the module never starts wsl.exe.
func (h *WSLHost) HostState(command string) (st ProvisionState, done bool) {
	image, owned := h.HasImage(), h.Owned()
	switch {
	case !image && !owned:
		return ProvisionState{Status: ProvisionMissing, Command: command, Detail: "the dedicated CI WSL2 distro is not provisioned"}, true
	case !image:
		// Provisioned before images were retained: a supervisor start must
		// begin from a fresh import, which needs the signed files again.
		return ProvisionState{Status: ProvisionMissing, Command: "citadel ci-runner unprovision, then " + command, Detail: "the signed CI image is not retained for re-imports"}, true
	case !h.SupervisorAlive():
		return ProvisionState{Status: ProvisionSupervisorDown, Detail: "the CI supervisor is not running; it starts from a fresh import of the signed image"}, true
	}
	return ProvisionState{}, false
}

func (h *WSLHost) image() (WSLProvision, error) {
	if h.ImageDir == "" {
		return WSLProvision{}, ErrNoImage
	}
	tag, err := readBoundedWSLFile(filepath.Join(h.ImageDir, wslImageTagFile), 128)
	if err != nil {
		return WSLProvision{}, ErrNoImage
	}
	p := WSLProvision{
		ReleaseTag: strings.TrimSpace(string(tag)),
		Checksums:  filepath.Join(h.ImageDir, wslImageChecksumsFile),
		Signature:  filepath.Join(h.ImageDir, wslImageSignatureFile),
		InstallDir: h.InstallDir,
	}
	if !releasesig.ValidTag(p.ReleaseTag) {
		return WSLProvision{}, ErrNoImage
	}
	p.Rootfs = filepath.Join(h.ImageDir, "citadel_"+p.ReleaseTag+"_wsl2_amd64.tar")
	for _, f := range []string{p.Rootfs, p.Checksums, p.Signature} {
		if fi, err := os.Lstat(f); err != nil || !fi.Mode().IsRegular() {
			return WSLProvision{}, ErrNoImage
		}
	}
	return p, nil
}

// RetainImage keeps a copy of the signed release files a provision used, so
// later re-imports need no operator step. Every re-import verifies the copy
// again, so it is not trusted for being on disk.
func (h *WSLHost) RetainImage(p WSLProvision) error {
	if h.ImageDir == "" || !releasesig.ValidTag(p.ReleaseTag) {
		return errors.New("cannot retain the CI WSL2 image")
	}
	if filepath.Base(p.Rootfs) != "citadel_"+p.ReleaseTag+"_wsl2_amd64.tar" {
		return fmt.Errorf("rootfs must be the WSL2 amd64 asset for %s", p.ReleaseTag)
	}
	parent := filepath.Dir(h.ImageDir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return err
	}
	staging := h.ImageDir + ".new-" + hex.EncodeToString(b[:])
	if err := os.Mkdir(staging, 0o700); err != nil {
		return err
	}
	done := false
	defer func() {
		if !done {
			_ = os.RemoveAll(staging)
		}
	}()
	for src, name := range map[string]string{
		p.Rootfs:    filepath.Base(p.Rootfs),
		p.Checksums: wslImageChecksumsFile,
		p.Signature: wslImageSignatureFile,
	} {
		if err := copyWSLImageFile(src, filepath.Join(staging, name)); err != nil {
			return fmt.Errorf("retain the CI WSL2 image: %w", err)
		}
	}
	if err := os.WriteFile(filepath.Join(staging, wslImageTagFile), []byte(p.ReleaseTag+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.RemoveAll(h.ImageDir); err != nil {
		return err
	}
	if err := os.Rename(staging, h.ImageDir); err != nil {
		return err
	}
	done = true
	return nil
}

func copyWSLImageFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return errors.New("release file is not a regular file")
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	return errors.Join(copyErr, out.Close())
}

// ForgetImage deletes the retained image (operator unprovision).
func (h *WSLHost) ForgetImage() error {
	if h.ImageDir == "" {
		return nil
	}
	return os.RemoveAll(h.ImageDir)
}

func (h *WSLHost) stopLocked() {
	if h.sup != nil {
		h.sup.Stop()
		h.sup = nil
	}
}

// unregisterLocked removes the distro this installation imported. A marker
// whose distro is already gone is stale and is removed with it.
func (h *WSLHost) unregisterLocked() error {
	if !h.Owned() {
		return nil
	}
	list, err := h.Runner.Run("--list", "--verbose")
	if err != nil && strings.TrimSpace(list) == "" {
		return fmt.Errorf("WSL2 unavailable: %w", err)
	}
	distros, err := WSLDistributions(list)
	if err != nil {
		return err
	}
	if _, exists := distros[CIDistro]; exists {
		if err := UnprovisionWSL(h.Runner, h.InstallDir); err != nil {
			return err
		}
	}
	if err := os.Remove(filepath.Join(h.InstallDir, wslOwnerFile)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Reimage replaces the distro with a fresh import of the retained image and
// starts the supervisor in it. Without a retained image it changes nothing
// and returns ErrNoImage.
func (h *WSLHost) Reimage(ctx context.Context, reason string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	p, err := h.image()
	if err != nil {
		return err
	}
	if reason == "supervisor_start" && !h.startedAt.IsZero() && h.MinRestart > 0 && h.now().Sub(h.startedAt) < h.MinRestart {
		return fmt.Errorf("the CI supervisor exited within %s of its start", h.MinRestart)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	h.stopLocked()
	if err := h.unregisterLocked(); err != nil {
		return fmt.Errorf("remove the old CI distro: %w", err)
	}
	provision := h.provision
	if provision == nil {
		provision = ProvisionWSL
	}
	if err := provision(h.Runner, p); err != nil {
		return fmt.Errorf("import the signed CI image: %w", err)
	}
	if h.Egress != nil {
		if err := h.Egress(); err != nil {
			return fmt.Errorf("confine the CI distro: %w", err)
		}
	}
	if h.StartSupervisor == nil {
		return errors.New("no CI supervisor launcher")
	}
	sup, err := h.StartSupervisor()
	if err != nil {
		return fmt.Errorf("start the CI supervisor: %w", err)
	}
	h.sup = sup
	h.startedAt = h.now()
	return nil
}

// Remove stops the supervisor and unregisters the distro. The retained image
// stays, so enabling the module again needs no operator step. It starts no
// process when this installation owns no distro.
func (h *WSLHost) Remove(ctx context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stopLocked()
	if err := ctx.Err(); err != nil {
		return err
	}
	return h.unregisterLocked()
}
