package jobprivacy

import (
	"errors"
	"strings"
	"testing"
)

func TestCobrowseTypedTextNeverEntersRetainedPayloadOrFailure(t *testing.T) {
	const secret = "SYNTHETIC-TYPED-SECRET-2053"
	payload := map[string]any{"action": CobrowseTypeAction, "text": secret, "session_id": "synthetic-session", "clear": "false"}
	retained, changed := Retained(CobrowseSession, payload)
	if !changed || retained[CobrowseTypeTextKey] != nil || retained["action"] != CobrowseTypeAction || payload[CobrowseTypeTextKey] != secret {
		t.Fatalf("unsafe retained type payload: %#v", retained)
	}
	for _, value := range []string{
		Text(CobrowseSession, payload, "failed to type "+secret),
		Text(CobrowseSession, payload, `failed to type "SYNTHETIC-TYPED-SECRET-2053"`),
		Error(CobrowseSession, payload, errors.New("failed to type "+secret)).Error(),
		FailureData(CobrowseSession, payload, errors.New("failed to type "+secret), map[string]any{"raw": secret})["error"].(string),
	} {
		if strings.Contains(value, secret) {
			t.Fatalf("typed content retained in failure: %q", value)
		}
	}
	if _, ok := FailureData(CobrowseSession, payload, errors.New(secret), map[string]any{"raw": secret})["raw"]; ok {
		t.Fatal("failure data retained raw typed content")
	}
	other, changed := Retained(CobrowseSession, map[string]any{"action": "click", "text": "safe-marker"})
	if changed || other["text"] != "safe-marker" {
		t.Fatal("unrelated action changed")
	}
}
