package worker

import (
	"testing"
	"time"
)

// TestEngineReadinessTablesUnchangedByRegistryMove pins the readiness paths and
// cold-start estimates this package hand-maintained before citadel #685 slice 3
// moved them into internal/engine. The values below are the pre-migration
// tables, copied verbatim, so the move is proven to change no behavior.
func TestEngineReadinessTablesUnchangedByRegistryMove(t *testing.T) {
	wantReady := map[string]string{
		"vllm":            "/health",
		"sglang":          "/health",
		"unlimited-ocr":   "/v1/models",
		"granite-docling": "/v1/models",
		"llamacpp":        "/v1/models",
		"llamampere":      "/v1/models",
		"bonsai":          "/v1/models",
		"basalt":          "/health",
		"ollama":          "/api/tags",
	}
	for backend, want := range wantReady {
		got, ok := EngineReadyPath(backend)
		if !ok || got != want {
			t.Errorf("EngineReadyPath(%q) = (%q, %v), want (%q, true)", backend, got, ok, want)
		}
	}
	// Backends with no readiness endpoint stay fail-open.
	for _, backend := range []string{"tei", "diffusers", "kokoro", "no-such-engine", ""} {
		if got, ok := EngineReadyPath(backend); ok {
			t.Errorf("EngineReadyPath(%q) = (%q, true), want absent", backend, got)
		}
	}

	wantLoad := map[string]time.Duration{
		"bonsai":          3 * time.Minute,
		"basalt":          3 * time.Minute,
		"vllm":            90 * time.Second,
		"sglang":          90 * time.Second,
		"unlimited-ocr":   90 * time.Second,
		"granite-docling": 90 * time.Second,
		"llamampere":      90 * time.Second,
		"llamacpp":        60 * time.Second,
		"ollama":          60 * time.Second,
		"tei":             60 * time.Second,
		"no-such-engine":  60 * time.Second,
		"":                60 * time.Second,
	}
	for backend, want := range wantLoad {
		if got := defaultLoadEstimate(backend); got != want {
			t.Errorf("defaultLoadEstimate(%q) = %v, want %v", backend, got, want)
		}
	}
}
