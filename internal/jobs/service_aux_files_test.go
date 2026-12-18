package jobs

import (
	"os"
	"path/filepath"
	"testing"

	embeddedservices "github.com/aceteam-ai/citadel-cli/services"
)

func TestPrepareEmbeddedComposeForStartOnWindows(t *testing.T) {
	dir := t.TempDir()
	servicesDir := filepath.Join(dir, "services")
	if err := os.MkdirAll(servicesDir, 0755); err != nil {
		t.Fatal(err)
	}
	h := NewServiceHandler(dir)
	svc := manifestService{Name: "unlimited-ocr", ComposeFile: "services/unlimited-ocr.yml"}
	composePath := filepath.Join(servicesDir, "unlimited-ocr.yml")
	if err := os.WriteFile(composePath, []byte(embeddedservices.ServiceMap[svc.Name]), 0600); err != nil {
		t.Fatal(err)
	}
	dockerfile := filepath.Join(servicesDir, "unlimited-ocr", "Dockerfile")
	if _, err := os.Stat(dockerfile); !os.IsNotExist(err) {
		t.Fatalf("precondition: Dockerfile should be absent, stat err=%v", err)
	}
	if err := h.prepareEmbeddedComposeForStartOnOS(svc, "windows"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dockerfile)
	if err != nil {
		t.Fatalf("Windows worker start did not materialize the Dockerfile: %v", err)
	}
	if string(got) != embeddedservices.UnlimitedOCRDockerfile {
		t.Fatal("materialized Dockerfile differs from the embedded one")
	}
}

func TestPrepareEmbeddedComposeForStartOnWindowsKeepsCPUReconciliationLinuxOnly(t *testing.T) {
	dir := t.TempDir()
	h := NewServiceHandler(dir)
	svc := manifestService{Name: "ollama", ComposeFile: "services/ollama.yml"}
	composePath := filepath.Join(dir, "services", "ollama.yml")
	if err := os.MkdirAll(filepath.Dir(composePath), 0755); err != nil {
		t.Fatal(err)
	}
	const existing = "# existing compose\n"
	if err := os.WriteFile(composePath, []byte(existing), 0600); err != nil {
		t.Fatal(err)
	}
	if err := h.prepareEmbeddedComposeForStartOnOS(svc, "windows"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(composePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != existing {
		t.Fatal("Windows worker start reconciled a Linux CPU compose variant")
	}
}
