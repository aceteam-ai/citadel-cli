package redis

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestDLQNeverRetainsTheNodePasscode(t *testing.T) {
	const pin = "synthetic-node-passcode-4821"
	for _, kind := range []string{"SHELL_COMMAND", "VNC_ACTIONS", "FILE_SCREENSHOT", "WORKFLOW_RUN"} {
		for _, multi := range []bool{false, true} {
			_, client, raw := setupMiniredis(t)
			ctx := context.Background()
			job := &Job{JobID: "fixture", Type: kind, Payload: map[string]any{"passcode": pin, "command": "true"}, RawData: map[string]any{"payload": pin}}
			var err error
			if multi {
				err = client.MoveToDLQFromQueue(ctx, "jobs:v1:integration-test", job, "failed: "+pin)
			} else {
				err = client.MoveToDLQ(ctx, job, "failed: "+pin)
			}
			if err != nil {
				t.Fatal(err)
			}
			entries, err := raw.XRange(ctx, "dlq:v1:integration-test", "-", "+").Result()
			if err != nil || len(entries) != 1 {
				t.Fatalf("%s: missing dead-letter entry", kind)
			}
			for key, field := range entries[0].Values {
				if text, ok := field.(string); ok && strings.Contains(text, pin) {
					t.Fatalf("%s: dead-letter field %q retained the passcode", kind, key)
				}
			}
			var payload map[string]any
			if err := json.Unmarshal([]byte(entries[0].Values["payload"].(string)), &payload); err != nil || payload["command"] != "true" {
				t.Fatalf("%s: DLQ payload lost its other fields: %v %v", kind, payload, err)
			}
			if job.Payload["passcode"] != pin {
				t.Fatalf("%s: DLQ retention must not mutate the in-flight payload", kind)
			}
		}
	}
}

func TestJobFormattingOmitsTheNodePasscode(t *testing.T) {
	const pin = "synthetic-node-passcode-4821"
	job := Job{JobID: "fixture", Type: "VNC_KEYS", Payload: map[string]any{"passcode": pin, "keys": "ctrl+c"}, RawPayload: []byte(pin), RawData: map[string]any{"payload": pin}}
	encoded, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	for _, rendered := range []string{string(encoded), fmt.Sprintf("%v", job), fmt.Sprintf("%+v", job)} {
		if strings.Contains(rendered, pin) {
			t.Fatalf("job rendering retained the passcode: %s", rendered)
		}
	}
	if !strings.Contains(string(encoded), "ctrl+c") {
		t.Fatalf("job rendering lost the other payload fields: %s", encoded)
	}
}

// The COBROWSE_SESSION profile "pin" never reaches a dead-letter entry or a
// rendering either.
func TestCobrowseProfilePINNeverRetained(t *testing.T) {
	const secret = "synthetic profile passphrase words"
	_, client, raw := setupMiniredis(t)
	ctx := context.Background()
	job := &Job{JobID: "fixture", Type: "COBROWSE_SESSION", Payload: map[string]any{"pin": secret, "action": "start"}, RawPayload: []byte(secret), RawData: map[string]any{"payload": secret}}
	if err := client.MoveToDLQ(ctx, job, "failed: "+secret); err != nil {
		t.Fatal(err)
	}
	entries, err := raw.XRange(ctx, "dlq:v1:integration-test", "-", "+").Result()
	if err != nil || len(entries) != 1 {
		t.Fatal("missing dead-letter entry")
	}
	for key, field := range entries[0].Values {
		if text, ok := field.(string); ok && strings.Contains(text, secret) {
			t.Fatalf("dead-letter field %q retained the pin", key)
		}
	}
	encoded, _ := json.Marshal(*job)
	for _, rendered := range []string{string(encoded), fmt.Sprintf("%v", *job), fmt.Sprintf("%+v", *job)} {
		if strings.Contains(rendered, secret) {
			t.Fatalf("job rendering retained the pin: %s", rendered)
		}
	}
}

// The sealed start envelopes (citadel-cli#2595) never reach a dead-letter
// entry or a rendering either.
func TestCobrowseSealedEnvelopesNeverRetained(t *testing.T) {
	const unlock = "synthetic-sealed-unlock-envelope"
	const share = "synthetic-sealed-share-envelope"
	_, client, raw := setupMiniredis(t)
	ctx := context.Background()
	job := &Job{JobID: "fixture", Type: "COBROWSE_SESSION",
		Payload:    map[string]any{"sealed_unlock": unlock, "sealed_share": share, "action": "start"},
		RawPayload: []byte(unlock + share), RawData: map[string]any{"payload": unlock + share}}
	if err := client.MoveToDLQ(ctx, job, "failed: "+unlock); err != nil {
		t.Fatal(err)
	}
	entries, err := raw.XRange(ctx, "dlq:v1:integration-test", "-", "+").Result()
	if err != nil || len(entries) != 1 {
		t.Fatal("missing dead-letter entry")
	}
	for key, field := range entries[0].Values {
		if text, ok := field.(string); ok && (strings.Contains(text, unlock) || strings.Contains(text, share)) {
			t.Fatalf("dead-letter field %q retained an envelope", key)
		}
	}
	encoded, _ := json.Marshal(*job)
	for _, rendered := range []string{string(encoded), fmt.Sprintf("%v", *job), fmt.Sprintf("%+v", *job)} {
		if strings.Contains(rendered, unlock) || strings.Contains(rendered, share) {
			t.Fatalf("job rendering retained an envelope: %s", rendered)
		}
	}
}
