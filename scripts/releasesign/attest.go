package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/releasesig"
)

const attestationDomain = "citadel-stage-a-attestation-v1\x00"

var (
	attestationTag    = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(?:[-+][0-9A-Za-z.-]+)?$`)
	attestationCommit = regexp.MustCompile(`^[0-9a-f]{40}$`)
	attestationDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func attestationStatement(tag string, releaseID int64, commit, receiptDigest string) ([]byte, error) {
	if !attestationTag.MatchString(tag) || releaseID <= 0 ||
		!attestationCommit.MatchString(commit) || !attestationDigest.MatchString(receiptDigest) {
		return nil, errors.New("invalid stage A attestation fields")
	}
	return []byte(attestationDomain + tag + "\x00" + strconv.FormatInt(releaseID, 10) +
		"\x00" + commit + "\x00" + receiptDigest + "\x00"), nil
}

func attestationKeyPath(private bool) (string, error) {
	home, err := platform.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return "", errors.New("stage A attestation key path unavailable")
	}
	name := "stage-a-attestation-ed25519.pub.pem"
	if private {
		name = "stage-a-attestation-ed25519.pem"
	}
	return filepath.Join(home, ".config", "citadel-release", name), nil
}

func updaterKey(pub ed25519.PublicKey) bool {
	for _, trusted := range releasesig.TrustedKeys() {
		if trusted.PublicKey.Equal(pub) {
			return true
		}
	}
	return false
}

func attestationPrivateKey() (ed25519.PrivateKey, error) {
	path, err := attestationKeyPath(true)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("stage A attestation private key unavailable")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("stage A attestation private key unavailable")
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" || strings.TrimSpace(string(rest)) != "" {
		return nil, errors.New("invalid stage A attestation private key")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("invalid stage A attestation private key")
	}
	priv, ok := key.(ed25519.PrivateKey)
	if !ok || updaterKey(priv.Public().(ed25519.PublicKey)) {
		return nil, errors.New("stage A attestation key must be distinct from updater keys")
	}
	return priv, nil
}

func attestationPublicKey() (ed25519.PublicKey, error) {
	path, err := attestationKeyPath(false)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 ||
		info.Mode().Perm()&0o022 != 0 {
		return nil, errors.New("pinned stage A attestation public key unavailable")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("pinned stage A attestation public key unavailable")
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "PUBLIC KEY" || strings.TrimSpace(string(rest)) != "" {
		return nil, errors.New("invalid pinned stage A attestation public key")
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, errors.New("invalid pinned stage A attestation public key")
	}
	pub, ok := key.(ed25519.PublicKey)
	if !ok || updaterKey(pub) {
		return nil, errors.New("stage A attestation key must be distinct from updater keys")
	}
	return pub, nil
}

func receiptSHA256(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > 65536 {
		return "", errors.New("stage A receipt unavailable or too large")
	}
	data, err := os.ReadFile(path)
	if err != nil || int64(len(data)) != info.Size() {
		return "", errors.New("stage A receipt unavailable or changed")
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func attestReceipt(tag string, releaseID int64, commit, receipt, out string) error {
	if out == "" {
		return errors.New("attest requires --out")
	}
	digest, err := receiptSHA256(receipt)
	if err != nil {
		return err
	}
	statement, err := attestationStatement(tag, releaseID, commit, digest)
	if err != nil {
		return err
	}
	priv, err := attestationPrivateKey()
	if err != nil {
		return err
	}
	signature, err := releasesig.Sign(priv, statement)
	if err != nil {
		return errors.New("stage A attestation signing failed")
	}
	if err := writeNew(out, signature); err != nil {
		return errors.New("stage A attestation output unavailable")
	}
	return nil
}

func verifyAttestation(tag string, releaseID int64, commit, receipt, signature string) error {
	digest, err := receiptSHA256(receipt)
	if err != nil {
		return err
	}
	statement, err := attestationStatement(tag, releaseID, commit, digest)
	if err != nil {
		return err
	}
	pub, err := attestationPublicKey()
	if err != nil {
		return err
	}
	info, err := os.Lstat(signature)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > 4096 {
		return errors.New("stage A attestation signature unavailable")
	}
	data, err := os.ReadFile(signature)
	if err != nil || int64(len(data)) != info.Size() {
		return errors.New("stage A attestation signature unavailable")
	}
	_, err = releasesig.VerifyWithKeys(statement, data, []releasesig.TrustedKey{{
		ID: releasesig.KeyID(pub), PublicKey: pub,
	}})
	if err != nil {
		return fmt.Errorf("stage A attestation verification failed: %w", err)
	}
	return nil
}
