package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// piTranscriptHeader is the first line of a pi v1.7.0 session file.
func piTranscriptHeader(version int) string {
	raw, _ := json.Marshal(map[string]any{"type": "session", "version": version, "id": transcriptSession, "timestamp": "2026-12-01T00:00:00.000Z", "cwd": "/work/app"})
	return string(raw) + "\n"
}

func piTranscriptLine(i int, message map[string]any) string {
	message["timestamp"] = int64(1764547200000) + int64(i)*1000
	raw, _ := json.Marshal(map[string]any{"type": "message", "id": fmt.Sprintf("%08x", i), "parentId": fmt.Sprintf("%08x", i-1),
		"timestamp": time.Date(2026, 12, 1, 0, 0, i, 0, time.UTC).Format("2006-01-02T15:04:05.000Z"), "message": message})
	return string(raw) + "\n"
}

func piResolver(env *transcriptEnv) SessionTranscriptConfig {
	cfg := env.handler().cfg
	resolve := cfg.Resolve
	cfg.Resolve = func(ctx context.Context, panePID, serverPID, harnessPID string) (string, string, error) {
		_, id, err := resolve(ctx, panePID, serverPID, harnessPID)
		return "pi", id, err
	}
	return cfg
}

// A bound pi lane is served through the same job, with the same payload and
// result contract as the other harnesses.
func TestSessionTranscriptReadServesAPiLane(t *testing.T) {
	body := piTranscriptHeader(3) +
		piTranscriptLine(1, map[string]any{"role": "user", "content": "pi question"}) +
		piTranscriptLine(2, map[string]any{"role": "assistant", "content": []map[string]any{
			{"type": "thinking", "thinking": "PLANTED-PI-THOUGHT", "thinkingSignature": "PLANTED-PI-SIGNATURE"},
			{"type": "text", "text": "pi answer"},
			{"type": "toolCall", "id": "c", "name": "read", "arguments": map[string]any{"path": "/work/app/main.go"}}}}) +
		piTranscriptLine(3, map[string]any{"role": "toolResult", "toolCallId": "c", "toolName": "read", "content": []map[string]any{{"type": "text", "text": "package main"}}, "details": map[string]any{"x": "PLANTED-PI-DETAILS"}})
	env := newTranscriptEnv([]byte(body))
	h := NewSessionTranscriptReadHandler(piResolver(env))
	out, reason := execTranscript(t, h, transcriptJob(nil))
	if reason != "" {
		t.Fatal(reason)
	}
	if out["harness"] != "pi" || out["adapter_version"] != "pi/1" || out["degraded"] != false || out["start_reached"] != true {
		t.Fatalf("envelope %v", out)
	}
	if got := strings.Join(turnTexts(out), "|"); got != "pi question|pi answer|" {
		t.Fatalf("turns %q", got)
	}
	raw, _ := json.Marshal(out)
	for _, banned := range []string{"PLANTED-PI-THOUGHT", "PLANTED-PI-SIGNATURE", "PLANTED-PI-DETAILS"} {
		if strings.Contains(string(raw), banned) {
			t.Fatalf("result contains %q: %s", banned, raw)
		}
	}
	if !strings.Contains(string(raw), "read") {
		t.Fatalf("tool call missing: %s", raw)
	}
	if index, ok := out["index"].(map[string]any); !ok || index["adapter_version"] != "pi/1" || index["harness"] != "pi" {
		t.Fatalf("index %v", out["index"])
	}
	if len(env.opened) == 0 || env.opened[0] != "pi:"+transcriptSession {
		t.Fatalf("opened %v", env.opened)
	}
	next, _ := out["newer_cursor"].(string)
	if next == "" {
		t.Fatal("no newer cursor")
	}
	env.src.b = append(env.src.b, piTranscriptLine(4, map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": "later"}}})...)
	out, reason = execTranscript(t, h, transcriptJob(map[string]any{"direction": "newer", "cursor": next}))
	if reason != "" || strings.Join(turnTexts(out), "|") != "later" {
		t.Fatalf("newer: %q %v", reason, out)
	}
}

func TestSessionTranscriptReadPiDegradesOnAnUnknownSchemaVersion(t *testing.T) {
	body := piTranscriptHeader(41) + piTranscriptLine(1, map[string]any{"role": "user", "content": "still readable"})
	env := newTranscriptEnv([]byte(body))
	out, reason := execTranscript(t, NewSessionTranscriptReadHandler(piResolver(env)), transcriptJob(nil))
	raw, _ := json.Marshal(out)
	if reason != "" || out["degraded"] != true || out["degraded_reason"] != "unsupported_schema_version" || strings.Join(turnTexts(out), "|") != "still readable" {
		t.Fatalf("reason %q result %s", reason, raw)
	}
}
