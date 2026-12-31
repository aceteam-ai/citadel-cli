package jobprivacy

import (
	"errors"
	"strings"
	"testing"
)

func TestCobrowseTaskDiagnosticsDropPageAndModelContent(t *testing.T) {
	const secret = "synthetic-page-secret"
	payload := map[string]any{"goal": secret, "start_url": "https://example.test/?token=" + secret}
	if retained, changed := Retained(CobrowseTask, payload); !changed || len(retained) != 0 {
		t.Fatalf("retained task payload = %v, changed = %t", retained, changed)
	}
	err := errors.New("browser extract failed: " + secret)
	for _, got := range []string{Text(CobrowseTask, payload, err.Error()), Error(CobrowseTask, payload, err).Error()} {
		if strings.Contains(got, secret) {
			t.Fatalf("task diagnostic leaked page content: %q", got)
		}
	}
	data := FailureData(CobrowseTask, payload, err, map[string]any{"page": secret, "terminal_failure": true})
	if strings.Contains(data["error"].(string), secret) || data["page"] != nil || data["terminal_failure"] != true {
		t.Fatalf("retained task failure = %v", data)
	}
}
