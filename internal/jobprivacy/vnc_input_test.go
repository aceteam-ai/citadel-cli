package jobprivacy

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// plainSHA256Digest is only the control for proving InputDigest is keyed.
func plainSHA256Digest(content string) string {
	sum := sha256.Sum256([]byte(content))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestInputDigestIsKeyedAndStableWithinProcess(t *testing.T) {
	const content = "SYNTHETIC-VNC-DIGEST-SECRET-2062"
	digest := InputDigest(content)
	if !strings.HasPrefix(digest, "hmac-sha256:") {
		t.Fatalf("digest is not a keyed HMAC-SHA256 value: %q", digest)
	}
	if digest == plainSHA256Digest(content) {
		t.Fatalf("digest is a plain sha256 of the input: %q", digest)
	}
	if again := InputDigest(content); again != digest {
		t.Fatalf("digest changed within one process: %q != %q", again, digest)
	}
	if other := InputDigest(content + "-other"); other == digest {
		t.Fatal("different inputs produced the same digest")
	}
}

// VNC_TYPE types literal text, which may be a password or other secret. The
// retained copy may keep only its size and a keyed content digest.
func TestVNCTypeTextNeverEntersRetainedCopies(t *testing.T) {
	const secret = "SYNTHETIC-VNC-TEXT-SECRET-2062"
	payload := map[string]any{VNCTypeTextKey: secret, "session_id": "synthetic-session"}
	retained, changed := Retained(VNCType, payload)
	if !changed {
		t.Fatal("text-bearing VNC_TYPE payload was not redacted")
	}
	if _, ok := retained[VNCTypeTextKey]; ok {
		t.Fatalf("retained VNC_TYPE payload kept text: %#v", retained)
	}
	if got := retained[VNCTypeTextKey+"_length"]; got != len(secret) {
		t.Fatalf("retained length = %v, want %d", got, len(secret))
	}
	if got := retained[VNCTypeTextKey+"_sha256"]; got != InputDigest(secret) {
		t.Fatalf("retained digest = %v, want %s", got, InputDigest(secret))
	}
	if payload[VNCTypeTextKey] != secret {
		t.Fatal("redaction mutated the in-flight payload")
	}

	reason := "type failed for " + secret
	failure := FailureData(VNCType, payload, errors.New(reason), map[string]any{"raw": secret, "terminal_failure": true})
	for _, value := range []string{
		Text(VNCType, payload, reason),
		Error(VNCType, payload, errors.New(reason)).Error(),
		failure["error"].(string),
	} {
		if strings.Contains(value, secret) {
			t.Fatalf("retained failure kept typed text: %q", value)
		}
		if !strings.Contains(value, fmt.Sprintf("length=%d", len(secret))) || !strings.Contains(value, InputDigest(secret)) {
			t.Fatalf("retained failure lost length or digest: %q", value)
		}
	}
	if _, ok := failure["raw"]; ok || failure["terminal_failure"] != true {
		t.Fatalf("failure data was not limited to the terminal marker: %#v", failure)
	}
}

// VNC_ACTIONS embeds type and printable key actions, so the whole action
// script is execution-only while its size and digest remain for diagnostics.
func TestVNCActionsInputNeverEntersRetainedCopies(t *testing.T) {
	const secret = `[{"type":"type","text":"SYNTHETIC-VNC-TEXT-SECRET-2062"},{"type":"key","key":"synthetic-key-secret"}]`
	payload := map[string]any{VNCActionsKey: secret, "session_id": "synthetic-session"}
	retained, changed := Retained(VNCActions, payload)
	if !changed {
		t.Fatal("action-bearing VNC_ACTIONS payload was not redacted")
	}
	if _, ok := retained[VNCActionsKey]; ok {
		t.Fatalf("retained VNC_ACTIONS payload kept actions: %#v", retained)
	}
	if got := retained[VNCActionsKey+"_length"]; got != len(secret) {
		t.Fatalf("retained length = %v, want %d", got, len(secret))
	}
	if got := retained[VNCActionsKey+"_sha256"]; got != InputDigest(secret) {
		t.Fatalf("retained digest = %v, want %s", got, InputDigest(secret))
	}
	if payload[VNCActionsKey] != secret {
		t.Fatal("redaction mutated the in-flight payload")
	}

	reason := "actions failed for " + secret
	failure := FailureData(VNCActions, payload, errors.New(reason), map[string]any{"raw": secret})
	for _, value := range []string{
		Text(VNCActions, payload, reason),
		Error(VNCActions, payload, errors.New(reason)).Error(),
		failure["error"].(string),
	} {
		if strings.Contains(value, secret) || strings.Contains(value, "SYNTHETIC-VNC-TEXT-SECRET-2062") || strings.Contains(value, "synthetic-key-secret") {
			t.Fatalf("retained failure kept action content: %q", value)
		}
		if !strings.Contains(value, InputDigest(secret)) {
			t.Fatalf("retained failure lost digest: %q", value)
		}
	}
	if _, ok := failure["raw"]; ok {
		t.Fatal("failure data retained action content")
	}
}

func TestVNCActionsNonStringInputIsDropped(t *testing.T) {
	const secret = "SYNTHETIC-VNC-TEXT-SECRET-2062"
	actions := []any{
		map[string]any{"type": "type", "text": secret},
		map[string]any{"type": "key", "key": "synthetic-key-secret"},
	}
	payload := map[string]any{VNCActionsKey: actions, "session_id": "synthetic-session"}
	retained, changed := Retained(VNCActions, payload)
	if !changed {
		t.Fatal("non-string action payload was not redacted")
	}
	if _, ok := retained[VNCActionsKey]; ok {
		t.Fatalf("retained VNC_ACTIONS payload kept actions: %#v", retained)
	}
	content := fmt.Sprint(actions)
	if got := retained[VNCActionsKey+"_length"]; got != len(content) {
		t.Fatalf("retained length = %v, want %d", got, len(content))
	}
	if got := retained[VNCActionsKey+"_sha256"]; got != InputDigest(content) {
		t.Fatalf("retained digest = %v, want %s", got, InputDigest(content))
	}
	failure := FailureData(VNCActions, payload, errors.New("actions failed for "+secret), map[string]any{"raw": actions})
	for _, value := range []string{fmt.Sprint(retained), failure["error"].(string)} {
		if strings.Contains(value, secret) || strings.Contains(value, "synthetic-key-secret") {
			t.Fatalf("retained non-string action input: %q", value)
		}
		if !strings.Contains(value, InputDigest(content)) {
			t.Fatalf("retained non-string action input lost digest: %q", value)
		}
	}
}

func TestVNCWithoutInputFieldIsUnchanged(t *testing.T) {
	for _, kind := range []string{VNCType, VNCActions} {
		payload := map[string]any{"session_id": "synthetic-session"}
		retained, changed := Retained(kind, payload)
		if changed || retained["session_id"] != "synthetic-session" {
			t.Fatalf("%s without input changed: %#v", kind, retained)
		}
	}
}
