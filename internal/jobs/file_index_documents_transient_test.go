package jobs

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/doctext"
	"github.com/aceteam-ai/citadel-cli/internal/doctext/doctexttest"
)

// A failure that comes from the machine (here, an extractor that cannot start)
// is reported but never remembered, so the same unchanged file indexes once the
// extractor works again.
func TestFileIndexDoesNotRememberTransientExtractionFailures(t *testing.T) {
	tei := fakeTEI(t)
	t.Setenv("CITADEL_TEI_URL", tei.URL)
	t.Setenv("CITADEL_INDEX_DB", "")

	ws := t.TempDir()
	writeDoc(t, ws, "good.pdf", doctexttest.PDF("The cat sat on the mat"))
	h := NewFileIndexHandler(ws, filepath.Join(t.TempDir(), "index.db"))

	restore := doctext.SetChildCommandForTest(func(string) (*exec.Cmd, error) {
		return exec.Command(filepath.Join(t.TempDir(), "no-such-extractor")), nil
	})
	first := runDocIndex(t, h, ws, nil)
	restore()
	if first.FilesFailed != 1 || first.FilesIndexed != 0 {
		t.Fatalf("first = %+v, want the file reported failed", first)
	}

	second := runDocIndex(t, h, ws, nil)
	if second.FilesIndexed != 1 || second.FilesFailed != 0 {
		t.Fatalf("second = %+v, want the unchanged PDF indexed once the extractor works", second)
	}
}
