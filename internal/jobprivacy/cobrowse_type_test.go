package jobprivacy

import (
	"errors"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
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

func TestCobrowseInputErrorsKeepSafeGuidance(t *testing.T) {
	payload := map[string]any{"action": "type", "text": "SYNTHETIC-TYPED-SECRET-2053"}
	if got := Error(CobrowseSession, payload, platform.ErrHandedOff).Error(); !strings.Contains(got, "cobrowse_resume") {
		t.Fatalf("handoff guidance lost: %q", got)
	}
	incomplete := &platform.ActionIncompleteError{
		Action: "type", Cause: errors.New("SYNTHETIC-TYPED-SECRET-2053"),
		Effects: platform.ActionEffects{Dispatched: true, TypedLength: 7, TypedUnconfirmed: true},
	}
	got := Error(CobrowseSession, payload, incomplete).Error()
	if strings.Contains(got, "SYNTHETIC-TYPED-SECRET-2053") || !strings.Contains(got, "input may have been sent") || !strings.Contains(got, "typed 7 characters") || !strings.Contains(got, "take a fresh screenshot") {
		t.Fatalf("unsafe or missing partial-effect guidance: %q", got)
	}
}

func TestCobrowsePrintableKeyNeverEntersRetainedPayloadOrFailure(t *testing.T) {
	const secret = "Ω"
	payload := map[string]any{"action": CobrowseKeyAction, "key": secret, "session_id": "synthetic-session"}
	retained, changed := Retained(CobrowseSession, payload)
	if !changed || retained[CobrowseKeyValueKey] != nil || payload[CobrowseKeyValueKey] != secret {
		t.Fatalf("unsafe retained key payload: %#v", retained)
	}
	for _, value := range []string{
		Text(CobrowseSession, payload, "key "+secret),
		Error(CobrowseSession, payload, errors.New("key "+secret)).Error(),
		FailureData(CobrowseSession, payload, errors.New(secret), map[string]any{"raw": secret})["error"].(string),
	} {
		if strings.Contains(value, secret) {
			t.Fatalf("key content retained in failure: %q", value)
		}
	}
	if _, ok := FailureData(CobrowseSession, payload, errors.New(secret), map[string]any{"raw": secret})["raw"]; ok {
		t.Fatal("failure data retained key content")
	}
}
