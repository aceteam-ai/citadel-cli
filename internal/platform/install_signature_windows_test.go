//go:build windows

package platform

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The existing Windows platform CI job runs TestWindows* tests. Exercise the
// bootstrap verifier with a synthetic key and local download fixtures there,
// under Windows PowerShell 5.1 and PowerShell 7. In GitHub Actions a missing
// edition fails the test (powerShellEditionsRequired).
func TestWindowsBootstrapSignatureVerification(t *testing.T) {
	runs, err := selectPowerShells(powerShellEditionsRequired(os.Getenv), exec.LookPath, probePowerShellEdition)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) == 0 {
		t.Skip("no PowerShell interpreter on this host")
	}
	for _, ps := range runs {
		t.Run(ps.edition, func(t *testing.T) { testBootstrapSignatureVerification(t, ps) })
	}
}

func probePowerShellEdition(exe string) (string, error) {
	out, err := exec.Command(exe, "-NoProfile", "-NonInteractive", "-Command", "$PSVersionTable.PSEdition").Output()
	if err != nil {
		return "", err
	}
	edition := strings.TrimSpace(string(out))
	if edition != "Desktop" && edition != "Core" {
		return "", fmt.Errorf("unrecognized PowerShell edition %q", edition)
	}
	return edition, nil
}

func testBootstrapSignatureVerification(t *testing.T, ps powerShellRun) {
	pub, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyHash := sha256.Sum256(pub)
	keyID := hex.EncodeToString(keyHash[:8])
	dir := t.TempDir()
	work := filepath.Join(dir, "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}
	archive := "citadel_v1.2.3_windows_amd64.zip"
	digest := sha256.Sum256([]byte("synthetic archive"))
	manifest := []byte(fmt.Sprintf("%x  %s\n", digest, archive))
	checksums := filepath.Join(dir, "checksums.txt")
	sigPath := filepath.Join(dir, "checksums.txt.sig")
	if err := os.WriteFile(checksums, manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	writeEnvelope := func(signature []byte, id string, extra string) {
		t.Helper()
		envelope := fmt.Sprintf(`{"v":1,"key_id":"%s","sig":"%s"%s}`+"\n", id, base64.StdEncoding.EncodeToString(signature), extra)
		if err := os.WriteFile(sigPath, []byte(envelope), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeEnvelope(ed25519.Sign(private, manifest), keyID, "")

	source, err := os.ReadFile(filepath.Join("..", "..", "install.ps1"))
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(string(source), "# Ed25519 verification for Windows PowerShell 5.1.")
	end := strings.Index(string(source), "# Colors for output")
	if start < 0 || end <= start {
		t.Fatal("installer verifier section not found")
	}
	// The edition guard makes a run under the wrong interpreter fail rather
	// than pass as if it covered the intended edition.
	helper := fmt.Sprintf("if ($PSVersionTable.PSEdition -cne '%s') { Write-Host 'expected PowerShell %s'; exit 2 }\n", ps.edition, ps.edition) +
		string(source[start:end])
	helper = strings.ReplaceAll(helper, "rTLR1+BJtYKtxOJJan2OUod9xZNl9F3nbPyAf0np0n8=", base64.StdEncoding.EncodeToString(pub))
	helper = strings.ReplaceAll(helper, "acc280898c1b8791", keyID)
	helper += `
function Invoke-WebRequest {
    param([string]$Uri, [string]$OutFile, [switch]$UseBasicParsing)
    $name = [IO.Path]::GetFileName(([Uri]$Uri).AbsolutePath)
    Copy-Item (Join-Path $env:CITADEL_TEST_FIXTURE $name) $OutFile -Force
}
try {
    Get-SignedArchiveHash 'https://example.invalid/releases' 'v1.2.3' 'citadel_v1.2.3_windows_amd64.zip' $env:CITADEL_TEST_WORK
    exit 0
} catch {
    Write-Host $_.Exception.Message
    exit 1
}
`
	helperPath := filepath.Join(dir, "helper.ps1")
	if err := os.WriteFile(helperPath, []byte(helper), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func() (string, error) {
		t.Helper()
		cmd := exec.Command(ps.exe, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", helperPath)
		cmd.Env = append(os.Environ(), "CITADEL_TEST_FIXTURE="+dir, "CITADEL_TEST_WORK="+work)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := run(); err != nil || !strings.Contains(out, hex.EncodeToString(digest[:])) {
		t.Fatalf("valid signature refused: %v: %s", err, out)
	}
	for _, tc := range []struct {
		name      string
		signature []byte
		id        string
		extra     string
	}{
		{"wrong key", func() []byte { _, other, _ := ed25519.GenerateKey(rand.Reader); return ed25519.Sign(other, manifest) }(), keyID, ""},
		{"unknown key", ed25519.Sign(private, manifest), "0000000000000000", ""},
		{"malformed envelope", ed25519.Sign(private, manifest), keyID, `,"extra":1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeEnvelope(tc.signature, tc.id, tc.extra)
			if out, err := run(); err == nil {
				t.Fatalf("invalid signature accepted: %s", out)
			}
		})
	}
	writeEnvelope(ed25519.Sign(private, manifest), keyID, "")
	if err := os.WriteFile(checksums, []byte(fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte("changed")), archive)), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := run(); err == nil {
		t.Fatalf("changed manifest accepted: %s", out)
	}
}
