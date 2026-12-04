package localmodels

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestInstallEnginePublishesOnlyAfterVerificationAndSmoke(t *testing.T) {
	archive := fixtureEngineZIP(t, map[string]string{"llama-server.exe": "fake engine"}, "")
	digest := sha256.Sum256(archive)
	asset := EngineAsset{Name: "fixture.zip", Size: int64(len(archive)), SHA256: fmt.Sprintf("%x", digest)}
	for _, tc := range []struct {
		name       string
		corrupt    bool
		smokeFails bool
	}{
		{name: "valid"},
		{name: "bad digest", corrupt: true},
		{name: "smoke refusal", smokeFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			download := func(_ context.Context, _ EngineAsset, output io.Writer) error {
				payload := archive
				if tc.corrupt {
					payload = append(bytes.Clone(archive), 'x')
				}
				_, err := output.Write(payload)
				return err
			}
			smoke := func(_ context.Context, server, variant string) error {
				if variant != "cpu" || filepath.Base(server) != "llama-server.exe" {
					t.Fatalf("unexpected smoke input: %s, %s", server, variant)
				}
				if tc.smokeFails {
					return fmt.Errorf("refused")
				}
				return nil
			}
			server, err := installEngine(context.Background(), root, "cpu", []EngineAsset{asset}, download, smoke)
			if (err != nil) != (tc.corrupt || tc.smokeFails) {
				t.Fatalf("installEngine() server = %q, error = %v", server, err)
			}
			published := filepath.Join(root, EngineBuild+"-cpu", "bin", "llama-server.exe")
			_, statErr := os.Stat(published)
			if (statErr == nil) != (err == nil) {
				t.Fatalf("published engine after error %v: stat = %v", err, statErr)
			}
			entries, readErr := os.ReadDir(root)
			if readErr != nil {
				t.Fatal(readErr)
			}
			for _, entry := range entries {
				if len(entry.Name()) >= 7 && entry.Name()[:7] == ".stage-" {
					t.Fatalf("staging directory remained after install: %s", entry.Name())
				}
			}
		})
	}
}
