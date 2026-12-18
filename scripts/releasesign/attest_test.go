package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/releasesig"
)

func fixtureAttestationKeys(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	directory := filepath.Join(home, ".config", "citadel-release")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	privateDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	publicDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "stage-a-attestation-ed25519.pem"),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "stage-a-attestation-ed25519.pub.pem"),
		pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicDER}), 0o644); err != nil {
		t.Fatal(err)
	}
	return pub, priv, directory
}

func TestStageAAttestationRoundTripAndBindings(t *testing.T) {
	_, _, directory := fixtureAttestationKeys(t)
	receipt := filepath.Join(directory, "macos-stage-a.json")
	signature := receipt + ".sig"
	if err := os.WriteFile(receipt, []byte(`{"synthetic":"receipt"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	commit := strings.Repeat("a", 40)
	attest := []string{"attest", "--tag", "v1.2.3", "--release-id", "8", "--commit", commit,
		"--receipt", receipt, "--out", signature}
	if err := run(attest); err != nil {
		t.Fatal(err)
	}
	verify := []string{"verify-attest", "--tag", "v1.2.3", "--release-id", "8", "--commit", commit,
		"--receipt", receipt, "--sig", signature}
	if err := run(verify); err != nil {
		t.Fatal(err)
	}
	for index, value := range map[int]string{2: "v1.2.4", 4: "9", 6: strings.Repeat("b", 40)} {
		bad := append([]string(nil), verify...)
		bad[index] = value
		if err := run(bad); err == nil {
			t.Fatalf("changed field %d verified", index)
		}
	}
	if err := os.WriteFile(receipt, []byte(`{"synthetic":"changed"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(verify); err == nil {
		t.Fatal("changed receipt verified")
	}
}

func TestStageAAttestationRefusesForgedWrongAndMissingKeys(t *testing.T) {
	_, _, directory := fixtureAttestationKeys(t)
	receipt := filepath.Join(directory, "macos-stage-a.json")
	signature := receipt + ".sig"
	if err := os.WriteFile(receipt, []byte(`{"synthetic":"receipt"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	commit := strings.Repeat("a", 40)
	if err := run([]string{"attest", "--tag", "v1.2.3", "--release-id", "8", "--commit", commit,
		"--receipt", receipt, "--out", signature}); err != nil {
		t.Fatal(err)
	}
	verify := []string{"verify-attest", "--tag", "v1.2.3", "--release-id", "8", "--commit", commit,
		"--receipt", receipt, "--sig", signature}
	data, _ := os.ReadFile(signature)
	original := append([]byte(nil), data...)
	data[len(data)-5] ^= 1
	if err := os.WriteFile(signature, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(verify); err == nil {
		t.Fatal("forged signature verified")
	}
	publicPath := filepath.Join(directory, "stage-a-attestation-ed25519.pub.pem")
	if err := os.Remove(publicPath); err != nil {
		t.Fatal(err)
	}
	if err := run(verify); err == nil {
		t.Fatal("missing pinned public key verified")
	}
	if err := os.WriteFile(signature, original, 0o644); err != nil {
		t.Fatal(err)
	}
	other, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKIXPublicKey(other)
	if err := os.WriteFile(publicPath,
		pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(verify); err == nil {
		t.Fatal("wrong pinned public key verified")
	}
	trusted := releasesig.TrustedKeys()[0].PublicKey
	if !updaterKey(trusted) {
		t.Fatal("updater public key not rejected")
	}
	der, _ = x509.MarshalPKIXPublicKey(trusted)
	if err := os.WriteFile(publicPath,
		pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(verify); err == nil || !strings.Contains(err.Error(), "distinct") {
		t.Fatalf("updater public key accepted: %v", err)
	}
}

func TestStageAAttestationKeyPathNotAcceptedOnArgv(t *testing.T) {
	if err := run([]string{"attest", "--key", "SENTINEL"}); err == nil {
		t.Fatal("private-key path flag accepted")
	}
	if err := run([]string{"verify-attest", "--key", "SENTINEL"}); err == nil {
		t.Fatal("public-key path flag accepted")
	}
}
