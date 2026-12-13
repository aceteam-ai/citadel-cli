package jobs

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

func TestCobrowseSessionViewportPayloadValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload map[string]string
	}{
		{"one dimension", map[string]string{"viewport_width": "390"}},
		{"nonnumeric", map[string]string{"viewport_width": "phone", "viewport_height": "844"}},
		{"too narrow", map[string]string{"viewport_width": "319", "viewport_height": "844"}},
		{"too tall", map[string]string{"viewport_width": "390", "viewport_height": "2161"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := map[string]string{"action": CobrowseSessionActionStart}
			for k, v := range tc.payload {
				start[k] = v
			}
			if _, err := runSession(t, start); err == nil || !strings.Contains(err.Error(), "viewport") {
				t.Fatalf("invalid start viewport: %v", err)
			}
			resize := map[string]string{"action": CobrowseSessionActionSetViewport, "session_id": "cb-missing"}
			for k, v := range tc.payload {
				resize[k] = v
			}
			if _, err := runSession(t, resize); err == nil || !strings.Contains(err.Error(), "viewport") {
				t.Fatalf("invalid resize viewport: %v", err)
			}
		})
	}
	if _, err := runSession(t, map[string]string{"action": CobrowseSessionActionSetViewport, "session_id": "cb-missing"}); err == nil || !strings.Contains(err.Error(), "viewport") {
		t.Fatalf("missing resize dimensions: %v", err)
	}
}

func TestCobrowseSessionViewportStatusWire(t *testing.T) {
	out, err := sessionStatusResult(platform.CobrowseSessionStatus{
		ID: "cb-test", ViewportControl: platform.CobrowseViewportV1,
		Viewport:   &platform.CobrowseDimensions{Width: 390, Height: 844},
		PageScroll: &platform.CobrowseDimensions{Width: 1200, Height: 2200},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		ViewportControl string                      `json:"viewport_control"`
		Viewport        platform.CobrowseDimensions `json:"viewport"`
		PageScroll      platform.CobrowseDimensions `json:"page_scroll"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got.ViewportControl != platform.CobrowseViewportV1 ||
		got.Viewport != (platform.CobrowseDimensions{Width: 390, Height: 844}) ||
		got.PageScroll != (platform.CobrowseDimensions{Width: 1200, Height: 2200}) {
		t.Fatalf("viewport status wire = %+v", got)
	}
}
