package cirunner

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type fakeWSL struct {
	list      string
	conf      string
	owner     string
	importErr error
	free      uint64
	calls     [][]string
}

func (f *fakeWSL) Run(args ...string) (string, error) {
	f.calls = append(f.calls, append([]string(nil), args...))
	switch args[0] {
	case "--list":
		return f.list, nil
	case "--import":
		if f.importErr != nil {
			return "", f.importErr
		}
		f.list += "\n" + CIDistro + " Arrêté 2\n"
		return "", nil
	case "-d":
		if args[len(args)-1] == "/etc/citadel-ci-owner" {
			return f.owner, nil
		}
		if len(args) > 6 && args[5] == "sh" {
			parts := strings.Split(args[len(args)-1], "'")
			if len(parts) > 3 {
				f.owner = parts[3]
			}
			return "", nil
		}
		return f.conf, nil
	default:
		return "", nil
	}
}
func (f *fakeWSL) AvailableDisk(string) (uint64, error) { return f.free, nil }

func TestWSLProvisionAndUnprovision(t *testing.T) {
	f := &fakeWSL{list: "NAME STATE VERSION\nUbuntu Arrêté 2\n", conf: "[automount]\nenabled = false\n[interop]\nenabled = false\nappendWindowsPath = false\n", free: 40 << 30}
	p := WSLProvision{InstallDir: filepath.Join(t.TempDir(), "wsl")}
	if err := provisionVerifiedWSL(f, p, 1<<30); err != nil {
		t.Fatal(err)
	}
	if err := UnprovisionWSL(f, p.InstallDir); err != nil {
		t.Fatal(err)
	}
	wantImport := []string{"--import", CIDistro, p.InstallDir, "", "--version", "2"}
	if !reflect.DeepEqual(f.calls[1], wantImport) {
		t.Fatalf("import: %v", f.calls[1])
	}
	for _, call := range f.calls {
		if len(call) > 1 && (call[0] == "--terminate" || call[0] == "--unregister") && call[1] != CIDistro {
			t.Fatalf("touched user distro: %v", call)
		}
	}
}

func TestWSLUnprovisionRefusesUnownedDistro(t *testing.T) {
	f := &fakeWSL{list: "NAME STATE VERSION\n" + CIDistro + " Stopped 2\n"}
	if err := UnprovisionWSL(f, t.TempDir()); err == nil {
		t.Fatal("unregistered a distro without matching ownership markers")
	}
	for _, call := range f.calls {
		if call[0] == "--terminate" || call[0] == "--unregister" {
			t.Fatalf("mutated unowned distro: %v", call)
		}
	}
}

func TestWSLUnprovisionRefusesMarkerMismatch(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, wslOwnerFile), []byte(strings.Repeat("a", 64)), 0600); err != nil {
		t.Fatal(err)
	}
	f := &fakeWSL{list: "NAME STATE VERSION\n" + CIDistro + " Stopped 2\n", owner: strings.Repeat("b", 64)}
	if err := UnprovisionWSL(f, dir); err == nil {
		t.Fatal("unregistered distro with mismatched ownership markers")
	}
	for _, call := range f.calls {
		if call[0] == "--terminate" || call[0] == "--unregister" {
			t.Fatalf("mutated a different distro: %v", call)
		}
	}
}

func TestWSLImportFailureDoesNotUnregisterExistingDistro(t *testing.T) {
	f := &fakeWSL{list: "NAME STATE VERSION\nUbuntu Running 2\n", free: 40 << 30, importErr: errors.New("name occupied")}
	err := provisionVerifiedWSL(f, WSLProvision{InstallDir: filepath.Join(t.TempDir(), "wsl")}, 1<<30)
	if err == nil {
		t.Fatal("accepted failed import")
	}
	for _, call := range f.calls {
		if call[0] == "--terminate" || call[0] == "--unregister" {
			t.Fatalf("removed distro after failed import: %v", call)
		}
	}
}

func TestWSLProvisionRefusesWSL1AndLowDisk(t *testing.T) {
	for _, tc := range []struct {
		name, list string
		free       uint64
		message    string
	}{
		{"wsl1", "NAME STATE VERSION\nUbuntu Running 1\n", 40 << 30, "only WSL1"},
		{"disk", "NAME STATE VERSION\nUbuntu Running 2\n", 1 << 30, "at least"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeWSL{list: tc.list, free: tc.free}
			err := provisionVerifiedWSL(f, WSLProvision{InstallDir: filepath.Join(t.TempDir(), "wsl")}, 1<<30)
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("got %v", err)
			}
			if len(f.calls) != 1 {
				t.Fatalf("unexpected mutation: %v", f.calls)
			}
		})
	}
}

func TestWSLBadHardeningCleansImportedDistro(t *testing.T) {
	f := &fakeWSL{list: "NAME STATE VERSION\nUbuntu Running 2\n", conf: "[automount]\nenabled=true\n", free: 40 << 30}
	if err := provisionVerifiedWSL(f, WSLProvision{InstallDir: filepath.Join(t.TempDir(), "wsl")}, 1<<30); err == nil {
		t.Fatal("accepted unsafe rootfs")
	}
	if got := f.calls[len(f.calls)-1]; !reflect.DeepEqual(got, []string{"--unregister", CIDistro}) {
		t.Fatalf("cleanup: %v", got)
	}
}

func TestWSLRootfsRefusesUnsignedAsset(t *testing.T) {
	p := WSLProvision{Rootfs: filepath.Join(t.TempDir(), "citadel_v1.2.3_wsl2_amd64.tar"), ReleaseTag: "v1.2.3"}
	if err := os.WriteFile(p.Rootfs, []byte("tar"), 0600); err != nil {
		t.Fatal(err)
	}
	p.Checksums = p.Rootfs
	p.Signature = p.Rootfs
	_, err := VerifyWSLRootfs(p)
	if err == nil {
		t.Fatal("accepted unsigned asset")
	}
}

func TestWSLRootfsStagesVerifiedBytesPrivately(t *testing.T) {
	source := filepath.Join(t.TempDir(), "rootfs.tar")
	original := []byte("verified archive bytes")
	if err := os.WriteFile(source, original, 0600); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(original)
	staged, size, cleanup, err := copyCheckedWSLRootfs(source, "rootfs.tar", hex.EncodeToString(digest[:]))
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if size != int64(len(original)) || staged == source {
		t.Fatalf("staged archive is not an independent copy: %q, %d", staged, size)
	}
	if err := os.WriteFile(source, []byte("replaced after verification"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(staged)
	if err != nil || string(got) != string(original) {
		t.Fatalf("staged archive changed with the source: %q, %v", got, err)
	}
	if info, err := os.Stat(staged); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("staged archive is not private: %v, %v", info, err)
	}
	cleanup()
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatalf("staged archive remained after cleanup: %v", err)
	}
}

func TestWSLConfRequiresAllHardening(t *testing.T) {
	if hardenedWSLConf("[automount]\nenabled=false\n[interop]\nenabled=false\n") {
		t.Fatal("accepted Windows PATH injection")
	}
}
