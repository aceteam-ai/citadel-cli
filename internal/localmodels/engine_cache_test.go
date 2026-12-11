package localmodels

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func TestCachedEngineArchiveUsesPinnedDigest(t *testing.T) {
	payload := []byte("pinned engine archive")
	sum := sha256.Sum256(payload)
	asset := EngineAsset{Name: "fixture.zip", Size: int64(len(payload)), SHA256: hex.EncodeToString(sum[:])}
	bad, good := t.TempDir(), t.TempDir()
	for _, dir := range []string{bad, good} {
		if err := os.Mkdir(filepath.Join(dir, "engines"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bad, "engines", asset.SHA256), bytes.Repeat([]byte("x"), len(payload)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(good, "engines", asset.SHA256), payload, 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	for _, source := range []string{bad, good} {
		hit, err := copyCachedEngineArchive(context.Background(), source, asset, &out)
		if err != nil {
			t.Fatal(err)
		}
		if hit {
			break
		}
	}
	if !bytes.Equal(out.Bytes(), payload) {
		t.Fatalf("cached engine bytes = %q", out.Bytes())
	}
}
