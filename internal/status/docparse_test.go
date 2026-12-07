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

// Both document-parse engines installed on one node are advertised side by
// side, each with its own native format (citadel-cli#2298 acceptance), and a
// granite-docling node with no model override advertises the 2B default.
func TestDocumentParseEngines_BothEnginesInstalledOneNode(t *testing.T) {
	dir := t.TempDir()
	svcDir := filepath.Join(dir, "services")
	if err := os.MkdirAll(svcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"unlimited-ocr", "granite-docling"} {
		if err := os.WriteFile(filepath.Join(svcDir, name+".yml"), []byte("services: {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	c := NewCollector(CollectorConfig{ConfigDir: dir})
	got := c.documentParseEngines(&NodeStatus{})
	want := []DocumentParseEngine{
		{Engine: "granite-docling", Model: "ibm-granite/granite-docling-v2-2b", Format: "doclang", Status: DocumentParseInstalled},
		{Engine: "unlimited-ocr", Model: "baidu/Unlimited-OCR", Format: "markdown", Status: DocumentParseInstalled},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	// A persisted override selects the 500M size.
	if err := os.WriteFile(filepath.Join(svcDir, "granite-docling.env"), []byte("GRANITE_DOCLING_MODEL=ibm-granite/granite-docling-v2-500m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got = c.documentParseEngines(&NodeStatus{})
	if len(got) != 2 || got[0].Model != "ibm-granite/granite-docling-v2-500m" {
		t.Fatalf("500m override: got %+v", got)
	}
}

// granite-docling is a swap candidate the way unlimited-ocr is: every table the
// hotswap path reads has an entry.
func TestGraniteDoclingIsASwapCandidate(t *testing.T) {
	if vars := EngineModelEnvVars("granite-docling"); !reflect.DeepEqual(vars, []string{"GRANITE_DOCLING_MODEL"}) {
		t.Errorf("model env vars = %v", vars)
	}
	if m, ok := EngineDefaultModel("granite-docling"); !ok || m != "ibm-granite/granite-docling-v2-2b" {
		t.Errorf("default model = %q %v", m, ok)
	}
	big := EngineModelVRAMEstimateMB("granite-docling", "ibm-granite/granite-docling-v2-2b")
	small := EngineModelVRAMEstimateMB("granite-docling", "ibm-granite/granite-docling-v2-500m")
	if EngineVRAMEstimateMB("granite-docling") != big || small <= 0 || small >= big {
		t.Errorf("estimates: engine=%d 2b=%d 500m=%d", EngineVRAMEstimateMB("granite-docling"), big, small)
	}
	if got := EngineTypeFromName("citadel-granite-docling"); got != "granite-docling" {
		t.Errorf("EngineTypeFromName = %q", got)
	}
}

// Through the real collectInstalledEngines path: a materialized granite-docling
// compose makes it an advertised, swappable (stopped) engine with its default
// model and VRAM estimate, and a persisted 500M override changes the model.
func TestCollectInstalledEngines_GraniteDoclingIsAdvertisedAsSwappable(t *testing.T) {
	stubHotswapPreflightPass(t)
	dir := t.TempDir()
	writeInstalledEngine(t, dir, "granite-docling", "")
	c := NewCollector(CollectorConfig{ConfigDir: dir, ModelHotswap: true})
	find := func() *ServiceInfo {
		engines := c.collectInstalledEngines(map[string]struct{}{}, map[string]struct{}{}, SystemMetrics{})
		for i := range engines {
			if engines[i].Name == "granite-docling" {
				return &engines[i]
			}
		}
		return nil
	}
	got := find()
	if got == nil {
		t.Fatal("granite-docling not advertised as installed")
	}
	if got.Status != ServiceStatusStopped || got.Resident == nil || *got.Resident ||
		len(got.Models) != 1 || got.Models[0] != "ibm-granite/granite-docling-v2-2b" ||
		got.VRAMEstimateMB != EngineVRAMEstimateMB("granite-docling") || got.SwapBlocked {
		t.Errorf("advertised = %+v", got)
	}
	writeInstalledEngine(t, dir, "granite-docling", "GRANITE_DOCLING_MODEL=ibm-granite/granite-docling-v2-500m\n")
	if got = find(); got == nil || got.Models[0] != "ibm-granite/granite-docling-v2-500m" {
		t.Errorf("500m override: %+v", got)
	}
}
