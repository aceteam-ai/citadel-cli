package cirunner

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type fakeWSL struct {
	list  string
	conf  string
	free  uint64
	calls [][]string
}

func (f *fakeWSL) Run(args ...string) (string, error) {
	f.calls = append(f.calls, append([]string(nil), args...))
	switch args[0] {
	case "--list":
		return f.list, nil
	case "--import":
		f.list += "\n" + CIDistro + " Arrêté 2\n"
		return "", nil
	case "-d":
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
	if err := UnprovisionWSL(f); err != nil {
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

func TestWSLConfRequiresAllHardening(t *testing.T) {
	if hardenedWSLConf("[automount]\nenabled=false\n[interop]\nenabled=false\n") {
		t.Fatal("accepted Windows PATH injection")
	}
}
