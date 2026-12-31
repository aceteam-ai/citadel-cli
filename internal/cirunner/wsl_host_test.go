package cirunner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type hostFakeWSL struct {
	registered bool
	owner      string
	calls      [][]string
}

func (f *hostFakeWSL) Run(args ...string) (string, error) {
	f.calls = append(f.calls, append([]string(nil), args...))
	switch args[0] {
	case "--list":
		out := "NAME STATE VERSION\nUbuntu Running 2\n"
		if f.registered {
			out += CIDistro + " Running 2\n"
		}
		return out, nil
	case "--unregister":
		f.registered = false
		return "", nil
	case "-d":
		if args[len(args)-1] == "/etc/citadel-ci-owner" {
			return f.owner, nil
		}
	}
	return "", nil
}

func (f *hostFakeWSL) AvailableDisk(string) (uint64, error) { return 40 << 30, nil }

type fakeSupervisor struct{ alive, stopped bool }

func (s *fakeSupervisor) Alive() bool { return s.alive && !s.stopped }
func (s *fakeSupervisor) Stop()       { s.stopped = true }

const testTag = "v1.2.3"

func retainedImageDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "image")
	src := t.TempDir()
	p := WSLProvision{
		Rootfs:     filepath.Join(src, "citadel_"+testTag+"_wsl2_amd64.tar"),
		Checksums:  filepath.Join(src, "checksums.txt"),
		Signature:  filepath.Join(src, "checksums.txt.sig"),
		ReleaseTag: testTag,
	}
	for _, f := range []string{p.Rootfs, p.Checksums, p.Signature} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h := &WSLHost{ImageDir: dir}
	if err := h.RetainImage(p); err != nil {
		t.Fatal(err)
	}
	return dir
}

// newTestHost provisions by recording the request: signature verification is
// covered by the provisioning tests, and here every import must come from the
// retained files.
func newTestHost(t *testing.T, f *hostFakeWSL, imageDir string) (*WSLHost, *[]WSLProvision, *[]*fakeSupervisor) {
	t.Helper()
	var imports []WSLProvision
	var sups []*fakeSupervisor
	install := filepath.Join(t.TempDir(), "wsl2")
	h := &WSLHost{
		Runner: f, InstallDir: install, ImageDir: imageDir,
		StartSupervisor: func() (WSLSupervisor, error) {
			s := &fakeSupervisor{alive: true}
			sups = append(sups, s)
			return s, nil
		},
	}
	h.provision = func(r WSLRunner, p WSLProvision) error {
		if f.registered {
			return errors.New("distro still registered during import")
		}
		imports = append(imports, p)
		f.registered = true
		f.owner = strings.Repeat("ab", 32)
		if err := os.MkdirAll(p.InstallDir, 0o700); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(p.InstallDir, wslOwnerFile), []byte(f.owner), 0o600)
	}
	return h, &imports, &sups
}

func TestWSLHostUnprovisionedNodeStartsNoWSL(t *testing.T) {
	f := &hostFakeWSL{}
	h, _, _ := newTestHost(t, f, filepath.Join(t.TempDir(), "image"))
	st, done := h.HostState("provision")
	if !done || st.Status != ProvisionMissing || st.Command != "provision" {
		t.Fatalf("state = %+v done=%v", st, done)
	}
	if err := h.Remove(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := h.Reimage(context.Background(), "supervisor_start"); !errors.Is(err, ErrNoImage) {
		t.Fatalf("reimage without an image = %v", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("a node without the module ran wsl.exe: %v", f.calls)
	}
}

func TestWSLHostSupervisorStartReimportsFromRetainedImage(t *testing.T) {
	f := &hostFakeWSL{}
	img := retainedImageDir(t)
	h, imports, sups := newTestHost(t, f, img)
	if st, done := h.HostState("provision"); !done || st.Status != ProvisionSupervisorDown {
		t.Fatalf("state before start = %+v", st)
	}
	if err := h.Reimage(context.Background(), "supervisor_start"); err != nil {
		t.Fatal(err)
	}
	if len(*imports) != 1 || len(*sups) != 1 || !h.SupervisorAlive() {
		t.Fatalf("imports=%d sups=%d", len(*imports), len(*sups))
	}
	p := (*imports)[0]
	if p.ReleaseTag != testTag || filepath.Dir(p.Rootfs) != img || p.InstallDir != h.InstallDir {
		t.Fatalf("import did not use the retained image: %+v", p)
	}
	if _, done := h.HostState("provision"); done {
		t.Fatal("a running supervisor must defer to the distro checks")
	}
	// A failed reset replaces the running distro: old supervisor stopped,
	// distro unregistered before the new import.
	if err := h.Reimage(context.Background(), "reset_failed"); err != nil {
		t.Fatal(err)
	}
	if !(*sups)[0].stopped || len(*imports) != 2 || !hasCall(f.calls, "--unregister") {
		t.Fatalf("reset_failed did not replace the distro: calls=%v", f.calls)
	}
	for _, c := range f.calls {
		if len(c) > 1 && (c[0] == "--unregister" || c[0] == "--terminate") && c[1] != CIDistro {
			t.Fatalf("touched another distribution: %v", c)
		}
		if c[0] == "--shutdown" {
			t.Fatal("shut down the whole WSL2 VM")
		}
	}
}

func TestWSLHostCrashLoopBacksOff(t *testing.T) {
	f := &hostFakeWSL{}
	h, imports, sups := newTestHost(t, f, retainedImageDir(t))
	now := time.Unix(1_800_000_000, 0)
	h.Now = func() time.Time { return now }
	h.MinRestart = 2 * time.Minute
	if err := h.Reimage(context.Background(), "supervisor_start"); err != nil {
		t.Fatal(err)
	}
	(*sups)[0].alive = false
	now = now.Add(time.Minute)
	if err := h.Reimage(context.Background(), "supervisor_start"); err == nil {
		t.Fatal("relaunched a supervisor that died within MinRestart")
	}
	now = now.Add(2 * time.Minute)
	if err := h.Reimage(context.Background(), "supervisor_start"); err != nil {
		t.Fatal(err)
	}
	if len(*imports) != 2 {
		t.Fatalf("imports = %d", len(*imports))
	}
}

func TestWSLHostRemoveUnregistersAndKeepsImage(t *testing.T) {
	f := &hostFakeWSL{}
	h, _, sups := newTestHost(t, f, retainedImageDir(t))
	if err := h.Reimage(context.Background(), "supervisor_start"); err != nil {
		t.Fatal(err)
	}
	if err := h.Remove(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.registered || h.Owned() || !(*sups)[0].stopped {
		t.Fatalf("remove left the distro: registered=%v owned=%v", f.registered, h.Owned())
	}
	if !h.HasImage() {
		t.Fatal("remove dropped the retained image")
	}
	n := len(f.calls)
	if err := h.Remove(context.Background()); err != nil || len(f.calls) != n {
		t.Fatalf("a second remove ran wsl.exe: err=%v", err)
	}
	if err := h.ForgetImage(); err != nil || h.HasImage() {
		t.Fatalf("forget: %v", err)
	}
}

func TestWSLHostRefusesToRemoveAnUnownedDistro(t *testing.T) {
	f := &hostFakeWSL{registered: true, owner: strings.Repeat("cd", 32)}
	h, imports, _ := newTestHost(t, f, retainedImageDir(t))
	if err := os.MkdirAll(h.InstallDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.InstallDir, wslOwnerFile), []byte(strings.Repeat("ab", 32)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.Reimage(context.Background(), "disabled"); err == nil {
		t.Fatal("re-imported over a distro this installation cannot prove it owns")
	}
	if hasCall(f.calls, "--unregister") || len(*imports) != 0 {
		t.Fatalf("calls = %v", f.calls)
	}
}

func TestWSLHostStaleMarkerIsClearedBeforeImport(t *testing.T) {
	f := &hostFakeWSL{}
	h, imports, _ := newTestHost(t, f, retainedImageDir(t))
	if err := os.MkdirAll(h.InstallDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.InstallDir, wslOwnerFile), []byte(strings.Repeat("ab", 32)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.Reimage(context.Background(), "supervisor_start"); err != nil {
		t.Fatal(err)
	}
	if len(*imports) != 1 {
		t.Fatal("no import after clearing a stale marker")
	}
}

func TestWSLHostOldProvisionWithoutImageAsksForReprovision(t *testing.T) {
	f := &hostFakeWSL{}
	h, _, _ := newTestHost(t, f, filepath.Join(t.TempDir(), "image"))
	if err := os.MkdirAll(h.InstallDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.InstallDir, wslOwnerFile), []byte(strings.Repeat("ab", 32)), 0o600); err != nil {
		t.Fatal(err)
	}
	st, done := h.HostState("provision")
	if !done || st.Status != ProvisionMissing || !strings.Contains(st.Command, "unprovision") {
		t.Fatalf("state = %+v", st)
	}
}

func TestWSLHostRetainImageRefusesAnotherAsset(t *testing.T) {
	h := &WSLHost{ImageDir: filepath.Join(t.TempDir(), "image")}
	src := filepath.Join(t.TempDir(), "citadel_"+testTag+"_linux_amd64.tar")
	if err := os.WriteFile(src, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.RetainImage(WSLProvision{Rootfs: src, Checksums: src, Signature: src, ReleaseTag: testTag}); err == nil {
		t.Fatal("retained a rootfs that is not the WSL2 asset")
	}
	if h.HasImage() {
		t.Fatal("partial image left behind")
	}
}

func hasCall(calls [][]string, first string) bool {
	for _, c := range calls {
		if len(c) > 0 && c[0] == first {
			return true
		}
	}
	return false
}
