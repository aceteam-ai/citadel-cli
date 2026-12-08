package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/sessiontranscript"
)

// qwenTranscriptLine is one ChatRecord as qwen-code v0.29.5 writes it.
func qwenTranscriptLine(i int, typ, role string, parts ...map[string]any) string {
	raw, _ := json.Marshal(map[string]any{
		"uuid": fmt.Sprintf("00000000-0000-4000-8000-%012d", i), "sessionId": transcriptSession,
		"timestamp": time.Date(2026, 12, 1, 0, 0, i, 0, time.UTC).Format(time.RFC3339), "type": typ,
		"provenance": map[string]string{"user": "real_user", "assistant": "assistant_output", "tool_result": "tool_result"}[typ],
		"cwd":        "/work/app", "version": "0.29.5", "message": map[string]any{"role": role, "parts": parts},
	})
	return string(raw) + "\n"
}

func qwenResolver(env *transcriptEnv) SessionTranscriptConfig {
	cfg := env.handler().cfg
	resolve := cfg.Resolve
	cfg.Resolve = func(ctx context.Context, panePID, serverPID, harnessPID string) (string, string, error) {
		_, id, err := resolve(ctx, panePID, serverPID, harnessPID)
		return "qwen", id, err
	}
	return cfg
}

// A bound Qwen Code lane is served through the same job, with the same
// payload and result contract as the other harnesses.
func TestSessionTranscriptReadServesAQwenLane(t *testing.T) {
	body := qwenTranscriptLine(1, "user", "user", map[string]any{"text": "qwen question"}) +
		qwenTranscriptLine(2, "assistant", "model", map[string]any{"text": "PLANTED-QWEN-THOUGHT", "thought": true}, map[string]any{"text": "qwen answer"},
			map[string]any{"functionCall": map[string]any{"name": "read_file", "args": map[string]any{"file_path": "/work/app/main.go"}}}) +
		qwenTranscriptLine(3, "tool_result", "user", map[string]any{"functionResponse": map[string]any{"name": "read_file", "response": map[string]any{"output": "package main"}}})
	env := newTranscriptEnv([]byte(body))
	h := NewSessionTranscriptReadHandler(qwenResolver(env))
	out, reason := execTranscript(t, h, transcriptJob(nil))
	if reason != "" {
		t.Fatal(reason)
	}
	if out["harness"] != "qwen" || out["adapter_version"] != "qwen/1" || out["degraded"] != false || out["start_reached"] != true {
		t.Fatalf("envelope %v", out)
	}
	if got := strings.Join(turnTexts(out), "|"); got != "qwen question|qwen answer|" {
		t.Fatalf("turns %q", got)
	}
	raw, _ := json.Marshal(out)
	if strings.Contains(string(raw), "PLANTED-QWEN-THOUGHT") || !strings.Contains(string(raw), "read_file") {
		t.Fatalf("result %s", raw)
	}
	if index, ok := out["index"].(map[string]any); !ok || index["adapter_version"] != "qwen/1" || index["harness"] != "qwen" {
		t.Fatalf("index %v", out["index"])
	}
	if len(env.opened) == 0 || env.opened[0] != "qwen:"+transcriptSession {
		t.Fatalf("opened %v", env.opened)
	}
	// Following forward and paging back use the same cursors.
	next, _ := out["newer_cursor"].(string)
	if next == "" {
		t.Fatal("no newer cursor")
	}
	env.src.b = append(env.src.b, qwenTranscriptLine(4, "assistant", "model", map[string]any{"text": "later"})...)
	out, reason = execTranscript(t, h, transcriptJob(map[string]any{"direction": "newer", "cursor": next}))
	if reason != "" || strings.Join(turnTexts(out), "|") != "later" {
		t.Fatalf("newer: %q %v", reason, out)
	}
}

func TestSessionTranscriptReadQwenDegradesOnAnUnknownVersion(t *testing.T) {
	line := strings.Replace(qwenTranscriptLine(1, "user", "user", map[string]any{"text": "still readable"}), `"version":"0.29.5"`, `"version":"99.0.1-planted"`, 1)
	env := newTranscriptEnv([]byte(line))
	out, reason := execTranscript(t, NewSessionTranscriptReadHandler(qwenResolver(env)), transcriptJob(nil))
	raw, _ := json.Marshal(out)
	if reason != "" || out["degraded"] != true || out["degraded_reason"] != sessiontranscript.ReasonVersion || strings.Contains(string(raw), "planted") ||
		strings.Join(turnTexts(out), "|") != "still readable" {
		t.Fatalf("reason %q result %s", reason, raw)
	}
}

// A hostile Qwen file cannot make one remote read touch more than the job
// budget plus the summary window.
func TestSessionTranscriptReadQwenHostileFileCostIsBounded(t *testing.T) {
	huge := qwenTranscriptLine(1, "assistant", "model", map[string]any{"text": strings.Repeat("a", 3<<20)})
	src := &countingSrc{line: []byte(huge), n: 40}
	env := newTranscriptEnv(nil)
	cfg := qwenResolver(env)
	cfg.Open = func(harness, id string) (*sessiontranscript.Reader, func() error, error) {
		r, err := sessiontranscript.NewReader(harness, id, src)
		return r, func() error { return nil }, err
	}
	out, reason := execTranscript(t, NewSessionTranscriptReadHandler(cfg), transcriptJob(nil))
	if reason != "" {
		t.Fatal(reason)
	}
	if limit := int64(JobReadBudget + 4<<20 + 1<<20); src.read > limit {
		t.Fatalf("one job read %d bytes, limit %d", src.read, limit)
	}
	if len(turnsOf(out)) == 0 || out["truncated"] != true || marshaledSize(t, out) > sessiontranscript.MaxPageBytes {
		t.Fatalf("oversized turn: truncated=%v", out["truncated"])
	}
}
