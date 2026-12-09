package bench

import (
	"embed"
	"fmt"
	"os"
	"path/filepath"
)

//go:embed sample/*.png sample/*.md
var sampleFS embed.FS

// WriteSample copies the embedded sample set into dir (created if absent) so
// LoadPageSet can read it. The set is synthetic; see sample_gen.go.
func WriteSample(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	entries, err := sampleFS.ReadDir("sample")
	if err != nil {
		return err
	}
	for _, e := range entries {
		data, err := sampleFS.ReadFile("sample/" + e.Name())
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, e.Name()), data, 0o644); err != nil {
			return fmt.Errorf("write sample %s: %w", e.Name(), err)
		}
	}
	return nil
}
