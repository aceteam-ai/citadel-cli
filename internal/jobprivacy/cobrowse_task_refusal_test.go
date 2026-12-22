package jobprivacy_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/jobprivacy"
	"github.com/aceteam-ai/citadel-cli/internal/jobs"
)

func TestCobrowseTaskPreservesOnlyTypedSetupPostureReason(t *testing.T) {
	refusal := &jobs.ShellRefusal{Reason: "setup_posture", Message: "private page content"}
	wrapped := fmt.Errorf("node gate: %w", refusal)
	got := jobprivacy.Error(jobprivacy.CobrowseTask, nil, wrapped)
	var body struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(got.Error()), &body); err != nil || body.Reason != "setup_posture" || body.Message == refusal.Message {
		t.Fatalf("safe refusal = %q, decode error = %v", got, err)
	}
	if !errors.Is(got, refusal) {
		t.Fatal("typed refusal was not retained for terminal classification")
	}
	data := jobprivacy.FailureData(jobprivacy.CobrowseTask, nil, wrapped, map[string]any{"private": "page content"})
	if data["reason"] != "setup_posture" || data["private"] != nil {
		t.Fatalf("safe failure data = %v", data)
	}

	// A page or model may return JSON that resembles a refusal. Text alone
	// must never grant it the node gate's safe diagnostic exception.
	spoofed := errors.New(refusal.Error())
	if got := jobprivacy.Error(jobprivacy.CobrowseTask, nil, spoofed).Error(); got == spoofed.Error() {
		t.Fatalf("untyped refusal was retained: %q", got)
	}
	if data := jobprivacy.FailureData(jobprivacy.CobrowseTask, nil, spoofed, nil); data["reason"] != nil {
		t.Fatalf("untyped refusal acquired a reason: %v", data)
	}
}
