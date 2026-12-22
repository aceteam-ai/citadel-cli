package jobprivacy

import (
	"errors"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

func TestCobrowseFillFieldsNeverEnterRetainedPayloadOrFailure(t *testing.T) {
	const secret = "SYNTHETIC-FILL-SECRET-2554"
	fields := `[{"selector":"#a","value":"` + secret + `"}]`
	payload := map[string]any{"action": CobrowseFillAction, CobrowseFillFieldsKey: fields, "session_id": "synthetic-session"}
	retained, changed := Retained(CobrowseSession, payload)
	if !changed || retained[CobrowseFillFieldsKey] != nil || retained["action"] != CobrowseFillAction || payload[CobrowseFillFieldsKey] != fields {
		t.Fatalf("unsafe retained fill payload: %#v", retained)
	}
	for _, value := range []string{
		Text(CobrowseSession, payload, "fill failed: "+secret),
		Error(CobrowseSession, payload, errors.New("fill failed: "+secret)).Error(),
		FailureData(CobrowseSession, payload, errors.New(secret), map[string]any{"raw": secret})["error"].(string),
	} {
		if strings.Contains(value, secret) {
			t.Fatalf("fill content retained in failure: %q", value)
		}
	}
}

// A fill validation refusal is a field index and a fixed reason, so it is kept.
func TestCobrowseFillRefusalKeepsItsFixedReason(t *testing.T) {
	payload := map[string]any{"action": CobrowseFillAction, CobrowseFillFieldsKey: `[]`}
	refusal := &platform.FillFieldError{Index: 3, Reason: "selector is required"}
	if got := Error(CobrowseSession, payload, refusal).Error(); got != "fill field 3: selector is required" {
		t.Fatalf("refusal = %q", got)
	}
	var fe *platform.FillFieldError
	if !errors.As(Error(CobrowseSession, payload, refusal), &fe) {
		t.Fatal("classification lost")
	}
}
