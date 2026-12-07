package status

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestDocumentParseEngines_RunningUsesReportedModel(t *testing.T) {
	c := NewCollector(CollectorConfig{ConfigDir: t.TempDir()})
	st := &NodeStatus{Services: []ServiceInfo{
		{Name: "unlimited-ocr", Status: ServiceStatusRunning, Models: []string{" baidu/Unlimited-OCR "}},
		{Name: "vllm", Status: ServiceStatusRunning, Models: []string{"some-chat-model"}},
	}}
	got := c.documentParseEngines(st)
	want := []DocumentParseEngine{{Engine: "unlimited-ocr", Model: "baidu/Unlimited-OCR", Format: "markdown", Status: DocumentParseRunning}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestDocumentParseEngines_InstalledFromComposeMarker(t *testing.T) {
	dir := t.TempDir()
	svcDir := filepath.Join(dir, "services")
	if err := os.MkdirAll(svcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(svcDir, "unlimited-ocr.yml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(svcDir, "unlimited-ocr.env"), []byte("OCR_SERVED_NAME=custom/ocr\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := NewCollector(CollectorConfig{ConfigDir: dir})
	got := c.documentParseEngines(&NodeStatus{})
	want := []DocumentParseEngine{{Engine: "unlimited-ocr", Model: "custom/ocr", Format: "markdown", Status: DocumentParseInstalled}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestDocumentParseEngines_StoppedServiceIsInstalled(t *testing.T) {
	c := NewCollector(CollectorConfig{})
	st := &NodeStatus{Services: []ServiceInfo{{Name: "unlimited-ocr", Status: ServiceStatusStopped, Models: []string{"m"}}}}
	got := c.documentParseEngines(st)
	if len(got) != 1 || got[0].Status != DocumentParseInstalled {
		t.Fatalf("got %+v", got)
	}
}

func TestDocumentParseEngines_NoneInstalledIsNilAndOmitted(t *testing.T) {
	c := NewCollector(CollectorConfig{ConfigDir: t.TempDir()})
	st := &NodeStatus{Services: []ServiceInfo{{Name: "vllm", Status: ServiceStatusRunning}}}
	if got := c.documentParseEngines(st); got != nil {
		t.Fatalf("got %+v, want nil", got)
	}
	st.DocumentParse = c.documentParseEngines(st)
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "document_parse") {
		t.Errorf("empty field not omitted: %s", raw)
	}
}

func TestDocumentParseEngines_JSONShape(t *testing.T) {
	raw, _ := json.Marshal(DocumentParseEngine{Engine: "e", Model: "m", Format: "markdown", Status: "running"})
	if string(raw) != `{"engine":"e","model":"m","format":"markdown","status":"running"}` {
		t.Errorf("json = %s", raw)
	}
}

// Collect must actually attach the field: this fails if the wiring in
// collector.go is dropped even though documentParseEngines itself is right.
func TestCollectAdvertisesInstalledDocumentParseEngine(t *testing.T) {
	dir := t.TempDir()
	svcDir := filepath.Join(dir, "services")
	if err := os.MkdirAll(svcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(svcDir, "unlimited-ocr.yml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := NewCollector(CollectorConfig{ConfigDir: dir}).Collect()
	if err != nil {
		t.Fatal(err)
	}
	var found *DocumentParseEngine
	for i := range st.DocumentParse {
		if st.DocumentParse[i].Engine == "unlimited-ocr" {
			found = &st.DocumentParse[i]
		}
	}
	if found == nil {
		t.Fatalf("document_parse missing from Collect output: %+v", st.DocumentParse)
	}
	if found.Format != "markdown" || found.Model != "baidu/Unlimited-OCR" {
		t.Errorf("entry = %+v", found)
	}
}
