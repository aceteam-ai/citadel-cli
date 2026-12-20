package workspaceproxy

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/browserurl"
)

func TestNodeGuardOwnsPrivateSocketAndCloses(t *testing.T) {
	guard, err := StartNodeGuard(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dirInfo, err := os.Stat(guard.Directory())
	if err != nil || dirInfo.Mode().Perm() != 0700 {
		t.Fatalf("run directory permissions: %v, %v", dirInfo, err)
	}
	socketInfo, err := os.Lstat(guard.Socket())
	if err != nil || socketInfo.Mode().Perm() != 0600 || socketInfo.Mode()&os.ModeSocket == 0 {
		t.Fatalf("socket permissions: %v, %v", socketInfo, err)
	}
	if guard.CanarySeen() {
		t.Fatal("unverified guard saw canary")
	}
	if err := guard.ReleaseAfterCanary(); err == nil {
		t.Fatal("released traffic before a canary")
	}
	dir := guard.Directory()
	guard.Close()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("run directory survived close: %v", err)
	}
}

func TestNodeGuardRequiresAbsoluteParent(t *testing.T) {
	if _, err := StartNodeGuard(filepath.Join("relative", "run")); err == nil {
		t.Fatal("accepted relative run directory")
	}
}

func TestNodeGuardRejectsNonUnixListener(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if _, err := browserurl.StartEgressGuardWithOptions(browserurl.EgressGuardOptions{Listener: listener}); err == nil {
		t.Fatal("guard accepted externally supplied TCP listener")
	}
}
