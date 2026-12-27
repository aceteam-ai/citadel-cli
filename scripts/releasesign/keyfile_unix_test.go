//go:build unix

package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestAttestationKeysRefuseForeignOwnerModeSymlinkFIFOAndSize(t *testing.T) {
	_, _, directory := fixtureAttestationKeys(t)
	privatePath := filepath.Join(directory, "stage-a-attestation-ed25519.pem")
	publicPath := filepath.Join(directory, "stage-a-attestation-ed25519.pub.pem")
	if _, err := attestationPrivateKey(); err != nil {
		t.Fatal(err)
	}
	if _, err := attestationPublicKey(); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"check-attest-key"}); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"check-attest-key", "--key", "SENTINEL"}); err == nil {
		t.Fatal("check-attest-key accepted a key path flag")
	}

	// Another uid owns both files: refused.
	t.Cleanup(func() { keyOwnerUID = os.Geteuid })
	keyOwnerUID = func() int { return os.Geteuid() + 1 }
	if _, err := attestationPrivateKey(); err == nil {
		t.Fatal("private key of another owner accepted")
	}
	if _, err := attestationPublicKey(); err == nil {
		t.Fatal("public key of another owner accepted")
	}
	if err := run([]string{"check-attest-key"}); err == nil {
		t.Fatal("check-attest-key accepted a key of another owner")
	}
	keyOwnerUID = os.Geteuid

	// Mode bits are judged on the opened file.
	if err := os.Chmod(publicPath, 0o664); err != nil {
		t.Fatal(err)
	}
	if _, err := attestationPublicKey(); err == nil {
		t.Fatal("group-writable public key accepted")
	}
	if err := os.Chmod(privatePath, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := attestationPrivateKey(); err == nil {
		t.Fatal("group-readable private key accepted")
	}

	// A symlink to a valid key is not followed.
	data, err := os.ReadFile(privatePath)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target.pem")
	if err := os.WriteFile(target, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(privatePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, privatePath); err != nil {
		t.Fatal(err)
	}
	if _, err := attestationPrivateKey(); err == nil {
		t.Fatal("symlinked private key accepted")
	}

	// An oversized file is refused.
	if err := os.Remove(privatePath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(privatePath, []byte(strings.Repeat("x", maxAttestationKeyBytes+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := attestationPrivateKey(); err == nil {
		t.Fatal("oversized private key accepted")
	}

	// A FIFO is refused without blocking the open.
	if err := os.Remove(privatePath); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(privatePath, 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	if _, err := attestationPrivateKey(); err == nil {
		t.Fatal("FIFO private key accepted")
	}
}
