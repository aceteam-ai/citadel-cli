package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestMeshChatDefaultIsDenyAll(t *testing.T) {
	c, err := LoadMeshChat(t.TempDir())
	if err != nil || len(c.ClientSocketUIDs) != 0 || c.ClientSocketPath != "" {
		t.Fatalf("missing file must be the deny-all default: %+v %v", c, err)
	}
}

func TestMeshChatRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if err := SaveMeshChat(dir, &MeshChat{ClientSocketUIDs: []uint32{1001, 1002}, ClientSocketPath: "/run/x.sock"}); err != nil {
		t.Fatal(err)
	}
	c, err := LoadMeshChat(dir)
	if err != nil || len(c.ClientSocketUIDs) != 2 || c.ClientSocketUIDs[1] != 1002 || c.ClientSocketPath != "/run/x.sock" {
		t.Fatalf("round trip: %+v %v", c, err)
	}
}

func TestMeshChatMalformedFileIsDenyAllWithError(t *testing.T) {
	dir := t.TempDir()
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
	dir := t.TempDir()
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
	dir := t.TempDir()
	real := filepath.Join(t.TempDir(), "elsewhere.yaml")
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
