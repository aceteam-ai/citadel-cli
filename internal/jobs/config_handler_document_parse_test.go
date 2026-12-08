package jobs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	citadelconfig "github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/engine"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
)

func applyDocumentParse(t *testing.T, h *ConfigHandler, setting any) string {
	t.Helper()
	body := map[string]any{"deviceName": "n"}
	if setting != nil {
		body["documentParse"] = setting
	}
	payload, _ := json.Marshal(body)
	out, err := h.Execute(JobContext{}, &nexus.Job{Type: "APPLY_DEVICE_CONFIG", Payload: map[string]string{"config": string(payload)}})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	return string(out)
}

func docParseHandler(t *testing.T) (*ConfigHandler, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SUDO_USER", "")
	dir := filepath.Join(home, "resolved-node")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	h := NewConfigHandler(dir)
	h.PermissionsDir = dir
	return h, dir
}

func TestApplyDeviceConfig_DocumentParseDefault(t *testing.T) {
	h, dir := docParseHandler(t)

	out := applyDocumentParse(t, h, map[string]any{"default": "granite-docling", "model": "500m"})
	if !strings.Contains(out, "granite-docling") {
		t.Fatalf("result: %q", out)
	}
	got, err := citadelconfig.LoadDocumentParse(dir)
	if err != nil || got.Default != "granite-docling" || got.Model != engine.GraniteDoclingModel500M {
		t.Fatalf("saved %+v, %v", got, err)
	}

	// An unrelated device config leaves it untouched.
	applyDocumentParse(t, h, nil)
	if got, _ := citadelconfig.LoadDocumentParse(dir); got.Default != "granite-docling" {
		t.Fatalf("an absent field changed the default: %+v", got)
	}

	// An invalid value is refused with a warning and the old file stays.
	for _, bad := range []map[string]any{
		{"default": "vllm"},
		{"default": "no-such-engine"},
		{"default": "granite-docling", "model": "70b"},
		{"default": "unlimited-ocr", "model": "2b"},
		{"model": "2b"},
	} {
		if out := applyDocumentParse(t, h, bad); !strings.Contains(out, "Warning: document parse default not changed") {
			t.Errorf("%v: result %q", bad, out)
		}
		if got, _ := citadelconfig.LoadDocumentParse(dir); got == nil || got.Default != "granite-docling" || got.Model != engine.GraniteDoclingModel500M {
			t.Errorf("%v changed the saved default: %+v", bad, got)
		}
	}

	// Switching and clearing.
	applyDocumentParse(t, h, map[string]any{"default": "unlimited-ocr"})
	if got, _ := citadelconfig.LoadDocumentParse(dir); got.Default != "unlimited-ocr" || got.Model != "" {
		t.Fatalf("switch: %+v", got)
	}
	if out := applyDocumentParse(t, h, map[string]any{"default": ""}); !strings.Contains(out, "cleared") {
		t.Fatalf("clear result: %q", out)
	}
	if got, _ := citadelconfig.LoadDocumentParse(dir); got.Default != "" {
		t.Fatalf("clear: %+v", got)
	}
}

// resolveRequiredVRAMBytes sizes a granite-docling start by the model the start
// carries, so a 500M start is not planned at the 2B's budget.
func TestResolveRequiredVRAMBytesIsPerModel(t *testing.T) {
	t.Setenv("CITADEL_RESOURCE_ISOLATION", "1")
	small := resolveRequiredVRAMBytes("granite-docling", map[string]string{"model": engine.GraniteDoclingModel500M})
	large := resolveRequiredVRAMBytes("granite-docling", map[string]string{"model": engine.GraniteDoclingModel2B})
	none := resolveRequiredVRAMBytes("granite-docling", map[string]string{})
	if small == 0 || small >= large {
		t.Fatalf("500M = %d, 2B = %d", small, large)
	}
	if none != large {
		t.Fatalf("no model = %d, want the engine-level (2B default) %d", none, large)
	}
}
