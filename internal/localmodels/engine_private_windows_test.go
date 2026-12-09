//go:build windows

package localmodels

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"path/filepath"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

func TestInstallEngineProtectsPublishedWindowsTree(t *testing.T) {
	archive := fixtureEngineZIP(t, map[string]string{"build/bin/Release/llama-server.exe": "fixture"}, "")
	digest := sha256.Sum256(archive)
	asset := EngineAsset{Name: "fixture.zip", Size: int64(len(archive)), SHA256: fmt.Sprintf("%x", digest)}
	root := filepath.Join(t.TempDir(), "engines")
	server, err := installEngine(context.Background(), root, "cpu", []EngineAsset{asset},
		func(_ context.Context, _ EngineAsset, out io.Writer) error {
			_, err := io.Copy(out, bytes.NewReader(archive))
			return err
		},
		func(context.Context, string, string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{root, filepath.Dir(filepath.Dir(server)), filepath.Dir(server)} {
		if err := platform.ValidatePrivateDir(dir); err != nil {
			t.Fatalf("engine directory %q has unsafe ACL: %v", dir, err)
		}
	}
	if err := platform.ValidatePrivateFile(server); err != nil {
		t.Fatalf("engine binary has unsafe ACL: %v", err)
	}
}
