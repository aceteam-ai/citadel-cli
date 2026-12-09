package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/worker"
)

// The real node handler set carries DOCUMENT_PARSE, and it is advertised only
// while a parser's compose file is materialized under the node's config dir.
func TestDocumentParseNodeHandlerWiring(t *testing.T) {
	t.Setenv("CITADEL_MODEL_HOTSWAP", "0") // no swap manager, no node-dir reads
	configDir := t.TempDir()
	handlers, _ := buildNodeJobHandlers(nodeJobHandlerOpts{
		OrgID: "org", NodeID: "1", WorkspaceDir: t.TempDir(), PermissionsDir: t.TempDir(), ConfigDir: configDir,
		ShellDisabled: true, DesktopDisabled: true, FilesDisabled: true,
		HandlerLog: func(string, ...any) {},
	})
	runner := worker.NewRunner(nil, handlers, worker.RunnerConfig{})
	if runner.CanHandle(worker.JobTypeDocumentParse) {
		t.Fatal("DOCUMENT_PARSE advertised with no parser installed")
	}
	if err := os.MkdirAll(filepath.Join(configDir, "services"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "services", "granite-docling.yml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !runner.CanHandle(worker.JobTypeDocumentParse) {
		t.Fatal("DOCUMENT_PARSE not advertised with a parser installed")
	}
	found := false
	for _, jt := range runner.SupportedJobTypes() {
		found = found || jt == worker.JobTypeDocumentParse
	}
	if !found {
		t.Fatal("not in SupportedJobTypes")
	}
}
