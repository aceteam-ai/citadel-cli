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
	os.Exit(m.Run())
}
