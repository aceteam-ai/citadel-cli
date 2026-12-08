package sessiontranscript

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

const qwenTestVersion = "0.29.5"

// qwenRec builds one ChatRecord line as qwen-code v0.29.5 writes it.
func qwenRec(i int, typ string, extra m) string {
	r := m{"uuid": fmt.Sprintf("00000000-0000-4000-8000-%012d", i), "sessionId": testID, "timestamp": stamp(i),
		"type": typ, "cwd": "/work/app", "version": qwenTestVersion}
	for k, v := range extra {
		r[k] = v
	}
	return jsonLine(r)
}

func qwenMsg(i int, typ, role string, parts ...m) string {
	provenance := map[string]string{"user": "real_user", "assistant": "assistant_output", "tool_result": "tool_result"}[typ]
	return qwenRec(i, typ, m{"provenance": provenance, "message": m{"role": role, "parts": parts}})
}

func qwenUser(i int, text string) string {
	return qwenMsg(i, "user", "user", m{"text": text})
}

func qwenAssistant(i int, text string) string {
	return qwenMsg(i, "assistant", "model", m{"text": text})
}

func qwenReader(t *testing.T, src Source) *Reader {
	t.Helper()
	return newTestReader(t, "qwen", src)
}

func TestTranscriptQwenFixtureNormalizesAndExcludesReasoning(t *testing.T) {
	raw, err := os.ReadFile("testdata/qwen/session.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	note, err := os.ReadFile("testdata/qwen/SOURCE.txt")
	if err != nil || !strings.Contains(string(note), qwenSchemaSource) || !strings.Contains(string(raw), `"version":"0.29.5"`) {
		t.Fatalf("fixture does not record the schema release the adapter follows: %v", err)
	}
	if qwenAdapter.tag != "qwen/1" || qwenAdapter.tested != "0.29.x" {
		t.Fatalf("adapter %q %q", qwenAdapter.tag, qwenAdapter.tested)
	}
	src := &memSource{}
	src.append(string(raw))
	p, err := qwenReader(t, src).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(p)
	for _, banned := range []string{"REASONING-SENTINEL", "SYSTEM-RECORD-SENTINEL", "TITLE-SENTINEL", "RESULT-DISPLAY-SENTINEL", "NOTIFICATION-SENTINEL", "SIDECHAIN-SENTINEL", "promptTokenCount"} {
		if strings.Contains(string(out), banned) {
			t.Fatalf("output contains %q: %s", banned, out)
		}
	}
	roles := []string{}
	for _, tn := range p.Turns {
		roles = append(roles, tn.Role)
	}
	if strings.Join(roles, ",") != "user,assistant,tool,assistant,user" || p.Degraded || !p.StartReached || p.AdapterVersion != "qwen/1" {
		t.Fatalf("roles %v page %+v", roles, p)
	}
	if p.Turns[0].Text != "What does main.go do?" || p.Turns[0].Time != "2026-12-01T10:00:03Z" || p.Turns[0].HarnessMessageID == "" {
		t.Fatalf("turn 0: %+v", p.Turns[0])
	}
	if p.Turns[1].Text != "I will read main.go." || !strings.Contains(p.Turns[1].ToolSummary, "read_file") || !strings.Contains(p.Turns[1].ToolSummary, "/work/app/main.go") {
		t.Fatalf("turn 1: %+v", p.Turns[1])
	}
	if !strings.Contains(p.Turns[2].ToolSummary, "package main") || !strings.Contains(p.Turns[2].ToolSummary, "result (") {
		t.Fatalf("turn 2: %+v", p.Turns[2])
	}
	if p.Turns[4].Text != "Thanks, now add a test." {
		t.Fatalf("turn 4: %+v", p.Turns[4])
	}
	idx, err := qwenReader(t, src).Summary(context.Background())
	if err != nil || idx.Harness != "qwen" || idx.Turns != 5 || !idx.TurnsExact || idx.AdapterVersion != "qwen/1" || idx.Digest != "Thanks, now add a test." {
		t.Fatalf("index %+v %v", idx, err)
	}
}

func TestTranscriptQwenReadsOnlyConversationFields(t *testing.T) {
	src := &memSource{}
	// Reasoning: every shape of the thought flag except a literal false.
	for i, flag := range []any{true, "true", 1, m{}} {
		src.append(qwenMsg(10+i, "assistant", "model", m{"text": fmt.Sprintf("THOUGHT-%d", i), "thought": flag}, m{"text": fmt.Sprintf("answer-%d", i)}))
	}
	src.append(qwenMsg(20, "assistant", "model", m{"text": "kept although flagged false", "thought": false, "thoughtSignature": "PLANTED-SIGNATURE"}))
	// An assistant record that holds only reasoning is not a turn.
	src.append(qwenMsg(21, "assistant", "model", m{"text": "ONLY-THOUGHT", "thought": true, "thoughtSignature": "PLANTED-SIGNATURE"}))
	// Fields outside message.parts are never read.
	src.append(qwenRec(22, "assistant", m{"provenance": "assistant_output",
		"message":       m{"role": "model", "parts": []m{{"text": "with extras"}, {"inlineData": m{"mimeType": "image/png", "data": "INLINE-DATA-SENTINEL"}}}},
		"usageMetadata": m{"promptTokenCount": "USAGE-SENTINEL"}, "toolCallResult": m{"resultDisplay": m{"fileDiff": "FILE-CONTENT-SENTINEL"}},
		"systemPayload": m{"displayText": "PAYLOAD-SENTINEL"}}))
	// Records the harness injected or that belong to a subagent.
	src.append(qwenRec(30, "user", m{"subtype": "notification", "provenance": "system", "message": m{"role": "user", "parts": []m{{"text": "INJECTED-NOTIFICATION"}}}}))
	src.append(qwenRec(31, "user", m{"subtype": "cron", "provenance": "system", "message": m{"role": "user", "parts": []m{{"text": "INJECTED-CRON"}}}}))
	src.append(qwenRec(32, "user", m{"subtype": "agent_message", "provenance": "external_agent", "message": m{"role": "user", "parts": []m{{"text": "INJECTED-AGENT"}}}}))
	src.append(qwenRec(39, "user", m{"subtype": "background_task_completed", "provenance": "real_user", "message": m{"role": "user", "parts": []m{{"text": "INJECTED-BACKGROUND"}}}}))
	src.append(qwenRec(33, "user", m{"provenance": "goal_runtime", "message": m{"role": "user", "parts": []m{{"text": "INJECTED-GOAL"}}}}))
	src.append(qwenRec(34, "assistant", m{"provenance": "assistant_output", "isSidechain": true, "message": m{"role": "model", "parts": []m{{"text": "SIDECHAIN"}}}}))
	src.append(qwenRec(35, "assistant", m{"provenance": "assistant_output", "agentId": "explore-1", "message": m{"role": "model", "parts": []m{{"text": "SUBAGENT"}}}}))
	src.append(qwenRec(36, "assistant", m{"subtype": "realtime_message", "message": m{"role": "model", "parts": []m{{"text": "REALTIME"}}}}))
	src.append(qwenRec(37, "system", m{"subtype": "chat_compression", "message": m{"role": "user", "parts": []m{{"text": "COMPRESSED-SYSTEM"}}}}))
	src.append(qwenRec(38, "assistant", m{"provenance": "assistant_output"})) // no message
	// What is human-typed stays.
	src.append(qwenRec(40, "user", m{"subtype": "mid_turn_user_message", "provenance": "real_user", "message": m{"role": "user", "parts": []m{{"text": "typed mid-turn"}}}}))
	src.append(qwenRec(41, "user", m{"provenance": "mod_prompt", "message": m{"role": "user", "parts": []m{{"text": "mod prompt"}}}}))
	p, err := qwenReader(t, src).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(p)
	for _, banned := range []string{"THOUGHT-", "ONLY-THOUGHT", "PLANTED-SIGNATURE", "INLINE-DATA-SENTINEL", "USAGE-SENTINEL", "FILE-CONTENT-SENTINEL", "PAYLOAD-SENTINEL",
		"INJECTED-", "SIDECHAIN", "SUBAGENT", "REALTIME", "COMPRESSED-SYSTEM"} {
		if strings.Contains(string(out), banned) {
			t.Fatalf("output contains %q: %s", banned, out)
		}
	}
	want := "answer-0,answer-1,answer-2,answer-3,kept although flagged false,with extras,typed mid-turn,mod prompt"
	if got := strings.Join(turnsOf(p), ","); got != want || p.Degraded || p.Skipped != 0 {
		t.Fatalf("turns %q page %+v", got, p)
	}
}

func TestTranscriptQwenToolRecords(t *testing.T) {
	src := &memSource{}
	src.append(qwenMsg(1, "assistant", "model",
		m{"functionCall": m{"id": "c1", "name": "run_shell_command", "args": m{"command": "ls -la"}}},
		m{"functionCall": m{"id": "c2", "args": m{"x": 1}}}))
	src.append(qwenMsg(2, "tool_result", "user",
		m{"functionResponse": m{"id": "c1", "name": "run_shell_command", "response": m{"output": "file-a\nfile-b"}}}))
	src.append(qwenMsg(3, "tool_result", "user",
		m{"functionResponse": m{"id": "c2", "name": "x", "response": m{"error": "boom", "output": "partial"}}}))
	src.append(qwenRec(4, "tool_result", m{"subtype": "tool_loop_end", "message": m{"role": "user", "parts": []m{{"text": "LOOP-END"}}}}))
	p, err := qwenReader(t, src).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Turns) != 3 || p.Turns[0].Role != "assistant" || p.Turns[0].Text != "" ||
		!strings.Contains(p.Turns[0].ToolSummary, "run_shell_command") || !strings.Contains(p.Turns[0].ToolSummary, "ls -la") || !strings.Contains(p.Turns[0].ToolSummary, "tool ") {
		t.Fatalf("calls: %+v", p.Turns)
	}
	if p.Turns[1].Role != "tool" || !strings.Contains(p.Turns[1].ToolSummary, "result (13 bytes)") || !strings.Contains(p.Turns[1].ToolSummary, "file-a") {
		t.Fatalf("result: %+v", p.Turns[1])
	}
	// A response with more than the output key is rendered as the JSON it is.
	if !strings.Contains(p.Turns[2].ToolSummary, "boom") || !strings.Contains(p.Turns[2].ToolSummary, "partial") || strings.Contains(p.Turns[2].ToolSummary, "LOOP-END") {
		t.Fatalf("structured result: %+v", p.Turns[2])
	}
}

func TestTranscriptQwenPageCapsAndClips(t *testing.T) {
	src := &memSource{}
	for i := 0; i < 120; i++ {
		src.append(qwenUser(i+1, fmt.Sprintf("turn-%03d", i)))
	}
	p, err := qwenReader(t, src).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Turns) != MaxPageTurns || p.Turns[0].Text != "turn-070" || p.Older == "" {
		t.Fatalf("turn cap: %d %q", len(p.Turns), p.Turns[0].Text)
	}
	big := &memSource{}
	for i := 0; i < 10; i++ {
		big.append(qwenAssistant(i+1, repeat("a", 30<<10)))
	}
	bp, err := qwenReader(t, big).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(bp)
	if len(raw) > MaxPageBytes || len(bp.Turns) != 2 {
		t.Fatalf("page bytes %d turns %d", len(raw), len(bp.Turns))
	}
	long := &memSource{}
	long.append(qwenAssistant(1, repeat("é", 40<<10)))
	lp, _ := qwenReader(t, long).Tail(context.Background())
	if tn := lp.Turns[0]; len(tn.Text) > MaxTurnTextBytes || !tn.Truncated || !strings.HasSuffix(tn.Text, TruncationMarker) {
		t.Fatalf("turn cap: %d %v", len(tn.Text), tn.Truncated)
	}
	body := "HEAD-" + repeat("x", 50000) + "-TAIL"
	res := &memSource{}
	res.append(qwenMsg(1, "tool_result", "user", m{"functionResponse": m{"name": "t", "response": m{"output": body}}}))
	rp, _ := qwenReader(t, res).Tail(context.Background())
	s := rp.Turns[0].ToolSummary
	if !strings.Contains(s, "HEAD-") || !strings.Contains(s, "-TAIL") || !strings.Contains(s, "bytes omitted") || len(s) > 2*ToolEdgeBytes+200 {
		t.Fatalf("collapse: len %d", len(s))
	}
	// An oversized line is skipped and counted, not decoded.
	skip := &memSource{}
	skip.append(qwenUser(1, "before"))
	skip.append(qwenUser(2, repeat("z", maxLineBytes+10)))
	skip.append(qwenUser(3, "after"))
	sp, err := qwenReader(t, skip).Tail(context.Background())
	if err != nil || sp.Skipped != 1 || strings.Join(turnsOf(sp), ",") != "before,after" {
		t.Fatalf("oversize: %+v %v", sp, err)
	}
}

func TestTranscriptQwenRedactsPlantedSecrets(t *testing.T) {
	secrets := []string{
		"ghp_" + repeat("aB3dE5gH7", 4),
		"AKIA" + repeat("Z", 16),
		"Authorization: Bearer zzzzzzzzzzzzzzzzzzzzzzzzzz",
		`{"password": "planted-hunter2-value"}`,
		"postgres://admin:planted-urlpw@db.example/app",
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJwbGFudGVkIn0.planted-sig-value",
		"-----BEGIN RSA PRIVATE KEY-----\nplanted-pem-body\n-----END RSA PRIVATE KEY-----",
	}
	frags := []string{"aB3dE5gH7", "AKIAZZ", "zzzzzzzzzzzz", "planted-hunter2", "planted-urlpw", "planted-sig", "planted-pem-body"}
	src := &memSource{}
	for i, s := range secrets {
		src.append(qwenAssistant(i+1, "before "+s+" after"))
		src.append(qwenUser(i+100, "user typed "+s))
	}
	// A secret that straddles the 32 KB cut must not survive as a fragment.
	src.append(qwenAssistant(20, repeat("a", MaxTurnTextBytes-len(TruncationMarker)-10)+secrets[0]+" tail"))
	src.append(qwenMsg(30, "tool_result", "user", m{"functionResponse": m{"name": "t", "response": m{"output": "out " + secrets[1]}}}))
	src.append(qwenMsg(31, "assistant", "model", m{"functionCall": m{"name": "run_shell_command", "args": m{"command": "curl -H '" + secrets[2] + "'"}}}))
	r := qwenReader(t, src)
	var all []Page
	cur := ""
	for {
		p, err := r.Before(context.Background(), cur)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, p)
		if p.Older == "" {
			break
		}
		cur = p.Older
	}
	raw, _ := json.Marshal(all)
	for _, f := range frags {
		if strings.Contains(string(raw), f) {
			t.Fatalf("secret fragment %q leaked", f)
		}
	}
	if strings.Contains(string(raw), "ghp_aB3") || !strings.Contains(string(raw), "[redacted]") {
		t.Fatal("straddling secret leaked a prefix or nothing was marked")
	}
	idx, err := r.Summary(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	rawIdx, _ := json.Marshal(idx)
	for _, f := range frags {
		if strings.Contains(string(rawIdx), f) {
			t.Fatalf("secret in index %q", f)
		}
	}
}

func TestTranscriptQwenRedactsQuotedToolCallSecrets(t *testing.T) {
	commands := []string{
		`export DB_PASSWORD="planted-pw-123"`,
		`curl -d '{"password":"planted-pw-456"}' https://x.example`,
	}
	src := &memSource{}
	for i, c := range commands {
		src.append(qwenMsg(i*10+1, "assistant", "model", m{"functionCall": m{"name": "run_shell_command", "args": m{"command": c}}}))
		src.append(qwenMsg(i*10+2, "tool_result", "user", m{"functionResponse": m{"name": "t", "response": m{"output": "ran: " + c}}}))
		// Structured arguments and an encoded document as the result.
		src.append(qwenMsg(i*10+3, "assistant", "model", m{"functionCall": m{"name": "env", "args": m{"password": "planted-pw-789", "auth": "planted-key-zzz", "nested": []m{{"api_token": "planted-pw-000"}}}}}))
		src.append(qwenMsg(i*10+4, "tool_result", "user", m{"functionResponse": m{"name": "t", "response": m{"output": jsonString(m{"output": c, "auth": "planted-key-zzz"})}}}))
		// A response that is not the usual {"output": ...} object.
		src.append(qwenMsg(i*10+5, "tool_result", "user", m{"functionResponse": m{"name": "t", "response": m{"error": c, "password": "planted-pw-789", "auth": "planted-key-zzz", "data": m{"api_token": "planted-pw-000"}}}}))
		src.append(qwenMsg(i*10+6, "tool_result", "user", m{"functionResponse": m{"name": "t", "response": "plain: " + c}}))
	}
	p, err := qwenReader(t, src).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(p)
	for _, frag := range []string{"planted-pw-123", "planted-pw-456", "planted-pw-789", "planted-pw-000", "planted-key-zzz"} {
		if strings.Contains(string(raw), frag) {
			t.Fatalf("leaked %q: %s", frag, raw)
		}
	}
	if len(p.Turns) != 12 || !strings.Contains(p.Turns[0].ToolSummary, "run_shell_command") || !strings.Contains(p.Turns[1].ToolSummary, "result") {
		t.Fatalf("tool summaries were dropped instead of redacted: %d turns", len(p.Turns))
	}
}

func TestTranscriptQwenRedactsBeforeClipping(t *testing.T) {
	secret := "ghp_" + repeat("aB3dE5gH7", 4)
	call := repeat("c", maxToolCallBytes-len(TruncationMarker)-10) + secret
	head := repeat("h", ToolEdgeBytes-10) + secret + repeat("m", 20000)
	tail := secret + repeat("y", ToolEdgeBytes-30)
	src := &memSource{}
	src.append(qwenMsg(1, "assistant", "model", m{"functionCall": m{"name": "Bash", "args": call}}))
	src.append(qwenMsg(2, "tool_result", "user", m{"functionResponse": m{"name": "t", "response": m{"output": head + tail}}}))
	src.append(qwenAssistant(3, repeat("a", MaxTurnTextBytes-len(TruncationMarker)-10)+secret+repeat("z", 20000)))
	p, err := qwenReader(t, src).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var all []string
	for _, tn := range p.Turns {
		all = append(all, tn.Text+tn.ToolSummary)
	}
	joined := strings.Join(all, "\n")
	for _, bad := range []string{"ghp_", "aB3dE5gH7aB3", "E5gH7aB3dE5"} {
		if strings.Contains(joined, bad) {
			t.Fatalf("fragment %q survived a clip", bad)
		}
	}
	if strings.Count(joined, "[redacted]") < 4 {
		t.Fatalf("expected each straddling secret replaced whole: %d", strings.Count(joined, "[redacted]"))
	}
}

func TestTranscriptQwenUnknownSchemaVersionDegrades(t *testing.T) {
	for _, version := range []string{"99.7.1-secret-schema-name", "unknown", "1.0.0"} {
		src := &memSource{}
		src.append(qwenRec(1, "user", m{"version": version, "provenance": "real_user", "message": m{"role": "user", "parts": []m{{"text": "still readable"}}}}))
		p, err := qwenReader(t, src).Tail(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(p)
		if !p.Degraded || p.DegradedReason != ReasonVersion || len(p.Turns) != 1 || p.Turns[0].Text != "still readable" {
			t.Fatalf("%s not degraded: %s", version, raw)
		}
		for _, echoed := range []string{"99.7.1", "secret-schema-name", "unknown", "1.0.0"} {
			if strings.Contains(string(raw), echoed) {
				t.Fatalf("raw schema %q echoed: %s", echoed, raw)
			}
		}
		idx, err := qwenReader(t, src).Summary(context.Background())
		if err != nil || !idx.Degraded {
			t.Fatalf("index not degraded: %+v %v", idx, err)
		}
	}
	// A recognized record type with an unrecognized shape is degraded, not dropped silently.
	for _, line := range []string{
		qwenRec(1, "assistant", m{"provenance": "assistant_output", "message": m{"role": "model", "parts": 42}}),
		qwenRec(1, "user", m{"version": 5, "provenance": "real_user", "message": m{"role": "user", "parts": []m{{"text": "x"}}}}),
	} {
		bad := &memSource{}
		bad.append(line)
		bp, err := qwenReader(t, bad).Tail(context.Background())
		if err != nil || !bp.Degraded || bp.DegradedReason != ReasonShape || bp.Skipped != 1 || len(bp.Turns) != 0 {
			t.Fatalf("shape: %+v %v", bp, err)
		}
	}
	// A line that is not JSON at all is ignored, and the supported version is not degraded.
	ok := &memSource{}
	ok.append("not json\n")
	ok.append(qwenUser(1, "fine"))
	op, _ := qwenReader(t, ok).Tail(context.Background())
	if op.Degraded || strings.Join(turnsOf(op), ",") != "fine" {
		t.Fatalf("supported version degraded: %+v", op)
	}
}

func TestTranscriptQwenCursorsRoundTrip(t *testing.T) {
	src := &memSource{}
	for i := 0; i < 60; i++ {
		src.append(qwenUser(i+1, fmt.Sprintf("turn-%02d", i)))
	}
	r := qwenReader(t, src)
	p, err := r.Tail(context.Background())
	if err != nil || len(p.Turns) != 50 || p.Newer == "" {
		t.Fatalf("tail: %+v %v", p, err)
	}
	src.append(qwenUser(100, "later"))
	np, err := r.After(context.Background(), p.Newer)
	if err != nil || strings.Join(turnsOf(np), ",") != "later" {
		t.Fatalf("after: %+v %v", np, err)
	}
	op, err := r.Before(context.Background(), p.Older)
	if err != nil || len(op.Turns) != 10 || !op.StartReached {
		t.Fatalf("before: %+v %v", op, err)
	}
	// A cursor from another harness's reader is refused.
	other := newTestReader(t, "claude", src)
	if _, err := other.Before(context.Background(), p.Older); err == nil {
		t.Fatal("a qwen cursor was accepted by a claude reader")
	}
}
