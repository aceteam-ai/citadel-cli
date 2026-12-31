package cirunner

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

type fakeWSL struct {
	list          string
	conf          string
	owner         string
	importErr     error
	ownerErr      error
	postListErr   error
	unregisterErr error
	imported      bool
	free          uint64
	calls         [][]string
}

func (f *fakeWSL) Run(args ...string) (string, error) {
	f.calls = append(f.calls, append([]string(nil), args...))
	switch args[0] {
	case "--list":
		if f.imported && f.postListErr != nil {
			return "", f.postListErr
		}
		return f.list, nil
	case "--import":
		if f.importErr != nil {
			return "", f.importErr
		}
		f.list += "\n" + CIDistro + " Arrêté 2\n"
		f.imported = true
		return "", nil
	case "-d":
		if args[len(args)-1] == "/etc/citadel-ci-owner" {
			return f.owner, nil
		}
		if len(args) > 6 && args[5] == "sh" {
			if f.ownerErr != nil {
				return "", f.ownerErr
			}
			parts := strings.Split(args[len(args)-1], "'")
			if len(parts) > 3 {
				f.owner = parts[3]
			}
			return "", nil
		}
		return f.conf, nil
	case "--unregister":
		return "", f.unregisterErr
	default:
		return "", nil
	}
}

func writeWSLFixtureTar(t *testing.T, conf string) string {
	return writeWSLFixtureTarEntries(t, []wslTarEntry{{name: "etc/wsl.conf", body: conf}})
}

type wslTarEntry struct {
	name string
	body string
}

func writeWSLFixtureTarEntries(t *testing.T, entries []wslTarEntry) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rootfs.tar")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := tar.NewWriter(f)
	for _, entry := range entries {
		if err := w.WriteHeader(&tar.Header{Name: entry.name, Mode: 0600, Size: int64(len(entry.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(entry.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWSLRejectsArchiveConfigAliasesBeforeImport(t *testing.T) {
	good := "[automount]\nenabled=false\n[interop]\nenabled=false\nappendWindowsPath=false\n"
	bad := "[automount]\nenabled=true\n[interop]\nenabled=false\nappendWindowsPath=false\n"
	for _, alias := range []string{"etc/./wsl.conf", "./etc/wsl.conf", "etc//wsl.conf", "etc/../etc/wsl.conf", "/etc/wsl.conf", "../etc/wsl.conf"} {
		t.Run(alias, func(t *testing.T) {
			for _, entries := range [][]wslTarEntry{
				{{name: "etc/wsl.conf", body: good}, {name: alias, body: bad}},
				{{name: alias, body: bad}},
			} {
				archive := writeWSLFixtureTarEntries(t, entries)
				f := &fakeWSL{list: "NAME STATE VERSION\nUbuntu Running 2\n", free: 40 << 30}
				err := provisionVerifiedWSL(f, WSLProvision{Rootfs: archive, InstallDir: t.TempDir()}, 1<<30)
				if err == nil || len(f.calls) != 0 {
					t.Fatalf("archive alias reached WSL: err=%v calls=%v", err, f.calls)
				}
			}
		})
	}
}

func TestWSLRejectsUnsafeTarBeforeImport(t *testing.T) {
	for _, conf := range []string{
		"[automount]\nenabled=true\n[interop]\nenabled=false\nappendWindowsPath=false\n",
		"[automount]\nenabled=false\n[interop]\nenabled=false\nappendWindowsPath=false\n[boot]\ncommand=echo unsafe\n",
		"[automount]\nenabled=true\nenabled=false\n[interop]\nenabled=false\nappendWindowsPath=false\n",
		"[automount]\nenabled=false\n[interop]\nenabled=false\nappendWindowsPath=false\n[boot] # comment\ncommand=echo unsafe\n",
		"[automount]\nenabled=false\n[interop]\nenabled=false\nappendWindowsPath=false\n[automount] # comment\nenabled=true\n",
		"\ufeff[automount]\nenabled=true\n[interop]\nenabled=false\nappendWindowsPath=false\n",
	} {
		f := &fakeWSL{list: "NAME STATE VERSION\nUbuntu Running 2\n", free: 40 << 30}
		err := provisionVerifiedWSL(f, WSLProvision{Rootfs: writeWSLFixtureTar(t, conf), InstallDir: t.TempDir()}, 1<<30)
		if err == nil || len(f.calls) != 0 {
			t.Fatalf("unsafe rootfs reached WSL: err=%v calls=%v", err, f.calls)
		}
	}
	good := "[automount]\nenabled=false\n[interop]\nenabled=false\nappendWindowsPath=false\n"
	if err := verifyStagedWSLConf(writeWSLFixtureTar(t, good)); err != nil {
		t.Fatalf("rejected hardened archive: %v", err)
	}
}

func TestWSLRollbackAfterPostImportFailures(t *testing.T) {
	for _, tc := range []struct {
		name        string
		ownerErr    error
		postListErr error
	}{
		{"owner marker", errors.New("cannot record owner"), nil},
		{"post-import list", nil, errors.New("cannot list")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeWSL{list: "NAME STATE VERSION\nUbuntu Running 2\n", free: 40 << 30, ownerErr: tc.ownerErr, postListErr: tc.postListErr}
			err := provisionVerifiedWSL(f, WSLProvision{InstallDir: t.TempDir()}, 1<<30)
			if err == nil {
				t.Fatal("accepted incomplete provisioning")
			}
			if got := f.calls[len(f.calls)-1]; !reflect.DeepEqual(got, []string{"--unregister", CIDistro}) {
				t.Fatalf("did not roll back imported distro: %v", f.calls)
			}
		})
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
	if info, err := os.Stat(staged); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0600) {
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
	good := "[automount]\nenabled=false\n[interop]\nenabled=false\nappendWindowsPath=false\n"
	if !hardenedWSLConf("# full-line comment\r\n" + strings.ReplaceAll(good, "\n", "\r\n")) {
		t.Fatal("rejected hardened config with full-line comments and CRLF")
	}
	for _, suffix := range []string{
		"[boot] # comment\ncommand=echo unsafe\n",
		"[automount] ; comment\nenabled=true\n",
		"unparsed line\n",
		"[network\n",
		"[other]\nkey=value\n",
		"[automount]\nenabled=false # comment\n",
	} {
		if hardenedWSLConf(good + suffix) {
			t.Fatalf("accepted ambiguous WSL config suffix %q", suffix)
		}
	}
	if hardenedWSLConf("\ufeff" + good) {
		t.Fatal("accepted a leading UTF-8 BOM")
	}
}
