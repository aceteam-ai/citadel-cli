//go:build linux

package housekeeping

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestObserveOpenHandlesIsPositiveEvidenceOnly(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "held")
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	if got := ObserveOpenHandles(context.Background(), root); got != Yes {
		t.Fatalf("open fixture: got %q, want yes", got)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got := ObserveOpenHandles(context.Background(), root); got != Unknown {
		t.Fatalf("closed fixture: got %q, want unknown", got)
	}
}

func TestObserveOpenHandlesInvalidInputRemainsUnknown(t *testing.T) {
	root := t.TempDir()
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		ctx  context.Context
		path string
	}{
		{context.Background(), "relative"},
		{context.Background(), link},
		{ctx, root},
		{nil, root},
	} {
		if got := ObserveOpenHandles(tc.ctx, tc.path); got != Unknown {
			t.Fatalf("invalid input: got %q, want unknown", got)
		}
	}
}
