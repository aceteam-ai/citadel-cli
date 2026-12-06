package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// trustedDir is a temp dir only this user can write, whatever the umask
// (t.TempDir's subdirectory follows it).
func trustedDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if err := os.Chmod(d, 0o755); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestMeshChatDefaultIsDenyAll(t *testing.T) {
	c, err := LoadMeshChat(trustedDir(t))
	if err != nil || len(c.ClientSocketUIDs) != 0 || c.ClientSocketPath != "" {
		t.Fatalf("missing file must be the deny-all default: %+v %v", c, err)
	}
}

func TestMeshChatRoundTrip(t *testing.T) {
	dir := trustedDir(t)
	if err := SaveMeshChat(dir, &MeshChat{ClientSocketUIDs: []uint32{1001, 1002}, ClientSocketPath: "/run/x.sock"}); err != nil {
		t.Fatal(err)
	}
	c, err := LoadMeshChat(dir)
	if err != nil || len(c.ClientSocketUIDs) != 2 || c.ClientSocketUIDs[1] != 1002 || c.ClientSocketPath != "/run/x.sock" {
		t.Fatalf("round trip: %+v %v", c, err)
	}
}

func TestMeshChatMalformedFileIsDenyAllWithError(t *testing.T) {
	dir := trustedDir(t)
	if err := os.WriteFile(filepath.Join(dir, "mesh-chat.yaml"), []byte("client_socket_uids: [not-a-number"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadMeshChat(dir)
	if err == nil || len(c.ClientSocketUIDs) != 0 {
		t.Fatalf("malformed file must fail closed: %+v %v", c, err)
	}
}

func TestMeshChatWritableByOthersIsNotTrusted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no unix modes")
	}
	dir := trustedDir(t)
	p := filepath.Join(dir, "mesh-chat.yaml")
	if err := os.WriteFile(p, []byte("client_socket_uids: [1234]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o666); err != nil {
		t.Fatal(err)
	}
	c, err := LoadMeshChat(dir)
	if !errors.Is(err, ErrMeshChatConfigUntrusted) || len(c.ClientSocketUIDs) != 0 {
		t.Fatalf("a world-writable allowlist must not be honoured: %+v %v", c, err)
	}
}

func TestMeshChatSymlinkIsNotTrusted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no symlinks")
	}
	dir := trustedDir(t)
	real := filepath.Join(trustedDir(t), "elsewhere.yaml")
	if err := os.WriteFile(real, []byte("client_socket_uids: [1234]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(dir, "mesh-chat.yaml")); err != nil {
		t.Fatal(err)
	}
	if c, err := LoadMeshChat(dir); err == nil || len(c.ClientSocketUIDs) != 0 {
		t.Fatalf("symlinked allowlist must be refused: %+v %v", c, err)
	}
}

func TestMeshChatDirectoryWritableByOthersIsNotTrusted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no unix modes")
	}
	dir := trustedDir(t)
	if err := SaveMeshChat(dir, &MeshChat{ClientSocketUIDs: []uint32{1234}}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	c, err := LoadMeshChat(dir)
	if !errors.Is(err, ErrMeshChatConfigUntrusted) || len(c.ClientSocketUIDs) != 0 {
		t.Fatalf("an allowlist in a directory others can write must not be honoured: %+v %v", c, err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if c, err := LoadMeshChat(dir); err != nil || len(c.ClientSocketUIDs) != 1 {
		t.Fatalf("a 0755 directory is fine: %+v %v", c, err)
	}
}
