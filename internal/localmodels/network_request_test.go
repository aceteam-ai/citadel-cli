package localmodels

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestLocalModelNetworkNeedsExplicitRequest(t *testing.T) {
	ctx := context.Background()
	ref := HFModelRef{Repo: "example/model-GGUF", Revision: "main"}
	checks := []struct {
		name string
		run  func(context.Context) error
	}{
		{"plan", func(ctx context.Context) error {
			_, err := PlanHFGGUF(ctx, ref, "Q4_K_M", GGUFHardware{}, 4096, false)
			return err
		}},
		{"model download", func(ctx context.Context) error {
			_, err := DownloadGGUF(ctx, t.TempDir(), ref, "Q4_K_M")
			return err
		}},
		{"engine archive", func(ctx context.Context) error {
			return DownloadWindowsEngineArchive(ctx, "cpu", 0, &bytes.Buffer{})
		}},
		{"engine install", func(ctx context.Context) error {
			_, err := InstallWindowsEngine(ctx, t.TempDir(), "cpu")
			return err
		}},
		{"basalt install", func(ctx context.Context) error {
			_, err := InstallWindowsBasalt(ctx, t.TempDir(), &bytes.Buffer{})
			return err
		}},
	}
	for _, check := range checks {
		t.Run(check.name, func(t *testing.T) {
			for _, request := range []context.Context{nil, ctx} {
				if err := check.run(request); err == nil || !strings.Contains(err.Error(), "explicit request") {
					t.Fatalf("unrequested network operation: %v", err)
				}
			}
		})
	}
	if err := requireExplicitNetworkRequest(WithExplicitNetworkRequest(ctx)); err != nil {
		t.Fatalf("explicit request refused: %v", err)
	}
	if err := requireExplicitNetworkRequest(WithExplicitNetworkRequest(nil)); err != nil {
		t.Fatalf("explicit request with no parent context refused: %v", err)
	}
}
