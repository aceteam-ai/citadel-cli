package jobs

import (
	"os"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/doctext"
)

// TestMain lets the test binary act as the PDF extraction child, which the
// indexer starts by re-executing os.Executable.
func TestMain(m *testing.M) {
	doctext.RunChildIfRequested()
	gpuComputeCapsFn = func() []string { return nil } // never query this machine's GPU
	os.Exit(m.Run())
}
