//go:build windows

package cirunner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowsHandoffRequiresRootSocket(t *testing.T) {
	for _, tc := range []struct {
		path string
		uid  int
	}{{"other.sock", 0}, {WSLHandoffSocket, 1}} {
		if _, err := CallFromUID(context.Background(), tc.path, tc.uid, Request{Op: OpStatus}); err == nil {
			t.Fatalf("accepted socket %q uid %d", tc.path, tc.uid)
		}
	}
}

func TestWindowsHandoffOutputCap(t *testing.T) {
	var out boundedWSLOutput
	if _, err := out.Write([]byte(strings.Repeat("x", maxHandoffMessage+16))); err != nil {
		t.Fatal(err)
	}
	if !out.overflow || len(out.data) != maxHandoffMessage+1 {
		t.Fatalf("capture was not bounded: bytes=%d overflow=%v", len(out.data), out.overflow)
	}
}

func TestWindowsHandoffRequiresOwnedHardenedWSL2(t *testing.T) {
	dir := t.TempDir()
	marker := strings.Repeat("a", 64)
	if err := os.WriteFile(filepath.Join(dir, wslOwnerFile), []byte(marker), 0600); err != nil {
		t.Fatal(err)
	}
	f := &fakeWSL{list: "NAME STATE VERSION\n" + CIDistro + " Running 2\n", owner: marker,
		conf: "[automount]\nenabled=false\n[interop]\nenabled=false\nappendWindowsPath=false\n"}
	if err := verifyWSLHandoffDistro(f, dir); err != nil {
		t.Fatal(err)
	}
	f.conf = "[automount]\nenabled=true\n[interop]\nenabled=false\nappendWindowsPath=false\n"
	if err := verifyWSLHandoffDistro(f, dir); err == nil {
		t.Fatal("accepted unhardened distro")
	}
	f.conf = "[automount]\nenabled=false\n[interop]\nenabled=false\nappendWindowsPath=false\n"
	f.list = "NAME STATE VERSION\n" + CIDistro + " Running 1\n"
	if err := verifyWSLHandoffDistro(f, dir); err == nil {
		t.Fatal("accepted WSL1 distro")
	}
}
