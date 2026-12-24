package sessiontranscript

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

// piHeader builds the first line of a pi session file as v1.7.0 writes it.
func piHeader(version any) string {
	h := m{"type": "session", "id": testID, "timestamp": stamp(0), "cwd": "/work/app"}
	if version != nil {
		h["version"] = version
	}
	return jsonLine(h)
}

// piEntry builds one message entry as SessionManager appends it.
func piEntry(i int, message m) string {
	message["timestamp"] = 1764583200000 + int64(i)*1000
	return jsonLine(m{"type": "message", "id": fmt.Sprintf("%08x", i), "parentId": fmt.Sprintf("%08x", i-1), "timestamp": stamp(i), "message": message})
}

func piUser(i int, text string) string {
	return piEntry(i, m{"role": "user", "content": text})
}

func piAssistant(i int, blocks ...m) string {
	return piEntry(i, m{"role": "assistant", "content": blocks, "api": "openai-completions", "provider": "local", "model": "demo", "stopReason": "stop",
		"usage": m{"input": 1, "output": 1, "totalTokens": 2, "cost": m{"total": 0}}})
}

func piSay(i int, text string) string { return piAssistant(i, m{"type": "text", "text": text}) }

func piResult(i int, text string) string {
	return piEntry(i, m{"role": "toolResult", "toolCallId": "c", "toolName": "read", "isError": false, "content": []m{{"type": "text", "text": text}}})
}

func piReader(t *testing.T, src Source) *Reader {
	t.Helper()
	return newTestReader(t, "pi", src)
}

// piSource is a source holding a version 3 header and then the given entries.
func piSource(entries ...string) *memSource {
	src := &memSource{}
	src.append(piHeader(3))
	for _, e := range entries {
		src.append(e)
	}
	return src
}

func TestTranscriptPiFixtureNormalizesAndExcludesReasoning(t *testing.T) {
	raw, err := os.ReadFile("testdata/pi/session.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	note, err := os.ReadFile("testdata/pi/SOURCE.txt")
	if err != nil || !strings.Contains(string(note), piSchemaSource) || !strings.Contains(string(raw), `"version":3`) {
		t.Fatalf("fixture does not record the release the adapter follows: %v", err)
	}
	if piAdapter.tag != "pi/1" || piAdapter.tested != "1.7.x" {
		t.Fatalf("adapter %q %q", piAdapter.tag, piAdapter.tested)
	}
	src := &memSource{}
	src.append(string(raw))
	p, err := piReader(t, src).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(p)
	for _, banned := range []string{"REASONING-SENTINEL", "SIGNATURE-SENTINEL", "SYSTEM-PROMPT-SENTINEL", "TOOL-DECL-SENTINEL", "DETAILS-SENTINEL",
		"EXTENSION-MESSAGE-SENTINEL", "COMPACTION-SUMMARY-SENTINEL", "TITLE-SENTINEL", "IMAGE-DATA-SENTINEL", "PRIVATE-COMMAND-SENTINEL", "PRIVATE-OUTPUT-SENTINEL", "totalTokens", "cacheRead"} {
		if strings.Contains(string(out), banned) {
			t.Fatalf("output contains %q: %s", banned, out)
		}
	}
	roles := []string{}
	for _, tn := range p.Turns {
		roles = append(roles, tn.Role)
	}
	// The abandoned branch stays: the file is a tree stored in file order.
	if strings.Join(roles, ",") != "user,assistant,tool,assistant,assistant,tool,user" || p.Degraded || !p.StartReached || p.AdapterVersion != "pi/1" {
		t.Fatalf("roles %v page %+v", roles, p)
	}
	if p.Turns[0].Text != "What does main.go do?" || p.Turns[0].Time != "2026-12-01T10:00:04Z" || p.Turns[0].HarnessMessageID != "00000004" {
		t.Fatalf("turn 0: %+v", p.Turns[0])
	}
	if p.Turns[1].Text != "I will read main.go." || !strings.Contains(p.Turns[1].ToolSummary, "read") || !strings.Contains(p.Turns[1].ToolSummary, "/work/app/main.go") {
		t.Fatalf("turn 1: %+v", p.Turns[1])
	}
	if !strings.Contains(p.Turns[2].ToolSummary, "package main") || !strings.Contains(p.Turns[2].ToolSummary, "result (") {
		t.Fatalf("turn 2: %+v", p.Turns[2])
	}
	if !strings.Contains(p.Turns[5].ToolSummary, "ls -la") || !strings.Contains(p.Turns[5].ToolSummary, "file-b") {
		t.Fatalf("bash turn: %+v", p.Turns[5])
	}
	if p.Turns[6].Text != "Thanks, now add a test." {
		t.Fatalf("turn 6: %+v", p.Turns[6])
	}
	idx, err := piReader(t, src).Summary(context.Background())
	if err != nil || idx.Harness != "pi" || idx.Turns != 7 || !idx.TurnsExact || idx.AdapterVersion != "pi/1" || idx.Digest != "Thanks, now add a test." || idx.Degraded {
		t.Fatalf("index %+v %v", idx, err)
	}
}

func TestTranscriptPiReadsOnlyConversationFields(t *testing.T) {
	src := piSource()
	// Reasoning, in every position, with signatures.
	src.append(piAssistant(1,
		m{"type": "thinking", "thinking": "THOUGHT-A", "thinkingSignature": "PLANTED-SIGNATURE"},
		m{"type": "text", "text": "answer-a", "textSignature": "PLANTED-SIGNATURE"},
		m{"type": "thinking", "thinking": "", "redacted": true, "thinkingSignature": "PLANTED-ENCRYPTED"}))
	// An assistant message that holds only reasoning is not a turn.
	src.append(piAssistant(2, m{"type": "thinking", "thinking": "ONLY-THOUGHT", "thinkingSignature": "PLANTED-SIGNATURE"}))
	// Fields outside the content blocks are never read.
	src.append(jsonLine(m{"type": "message", "id": "0000000a", "parentId": nil, "timestamp": stamp(3), "message": m{
		"role": "assistant", "content": []m{{"type": "text", "text": "with extras"}},
		"usage": m{"input": "USAGE-SENTINEL"}, "diagnostics": []m{{"detail": "DIAG-SENTINEL"}}, "errorMessage": "ERROR-SENTINEL", "responseId": "RESPONSE-SENTINEL"}}))
	src.append(piEntry(4, m{"role": "toolResult", "toolCallId": "c", "toolName": "read", "content": []m{{"type": "text", "text": "tool out"}, {"type": "image", "data": "INLINE-IMAGE-SENTINEL", "mimeType": "image/png"}},
		"details": m{"body": "DETAILS-SENTINEL"}, "usage": m{"total": "NESTED-USAGE"}, "nestedCalls": m{"calls": []m{{"name": "NESTED-CALL-SENTINEL"}}}}))
	src.append(piEntry(5, m{"role": "user", "content": []m{{"type": "text", "text": "typed"}, {"type": "image", "data": "IMAGE-DATA-SENTINEL", "mimeType": "image/png"}}}))
	// Not conversation: the prompt, extension text, summaries and an unknown role.
	src.append(piEntry(10, m{"role": "system", "content": "", "sections": m{"preamble": "SYSTEM-SENTINEL"}, "toolsAdded": []m{{"name": "x", "description": "TOOLDECL-SENTINEL"}}}))
	src.append(piEntry(9, m{"role": "system", "content": "SYSTEM-CONTENT-SENTINEL"}))
	src.append(piEntry(9, m{"role": "system", "content": []m{{"type": "text", "text": "SYSTEM-BLOCK-SENTINEL"}}}))
	src.append(piEntry(11, m{"role": "custom", "customType": "ext", "content": "CUSTOM-ROLE-SENTINEL", "display": true}))
	src.append(piEntry(12, m{"role": "branchSummary", "summary": "BRANCH-SUMMARY-SENTINEL", "fromId": "x"}))
	src.append(piEntry(13, m{"role": "compactionSummary", "summary": "COMPACTION-ROLE-SENTINEL", "tokensBefore": 1}))
	src.append(piEntry(14, m{"role": "somethingNew", "content": "UNKNOWN-ROLE-SENTINEL"}))
	for i, e := range []m{
		{"type": "custom_message", "customType": "ext", "content": "CUSTOM-ENTRY-SENTINEL", "display": true},
		{"type": "compaction", "summary": "COMPACTION-ENTRY-SENTINEL", "firstKeptEntryId": "a", "tokensBefore": 1},
		{"type": "branch_summary", "fromId": "a", "summary": "BRANCH-ENTRY-SENTINEL"},
		{"type": "context_edit", "targetId": "a", "replacement": "CONTEXT-EDIT-SENTINEL"},
		{"type": "custom", "customType": "ext", "data": m{"x": "CUSTOM-DATA-SENTINEL"}},
		{"type": "label", "targetId": "a", "label": "LABEL-SENTINEL"},
		{"type": "session_info", "name": "NAME-SENTINEL"},
		{"type": "usage", "kind": "x", "usage": m{"totalTokens": "USAGE-ENTRY-SENTINEL"}},
		{"type": "model_change", "provider": "p", "modelId": "MODEL-SENTINEL"},
		{"type": "thinking_level_change", "thinkingLevel": "high"},
	} {
		e["id"], e["parentId"], e["timestamp"] = fmt.Sprintf("%08x", 100+i), nil, stamp(20+i)
		src.append(jsonLine(e))
	}
	// A user bash command is shown; one the user kept out of the context is not.
	src.append(piEntry(30, m{"role": "bashExecution", "command": "ls", "output": "shown-output", "exitCode": 0, "cancelled": false, "truncated": false}))
	src.append(piEntry(31, m{"role": "bashExecution", "command": "echo HIDDEN-COMMAND", "output": "HIDDEN-OUTPUT", "exitCode": 0, "excludeFromContext": true}))
	src.append(piEntry(32, m{"role": "bashExecution", "command": "ls", "output": "included-false", "exitCode": 0, "excludeFromContext": false}))
	p, err := piReader(t, src).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(p)
	for _, banned := range []string{"THOUGHT-A", "ONLY-THOUGHT", "PLANTED-SIGNATURE", "PLANTED-ENCRYPTED", "USAGE-SENTINEL", "DIAG-SENTINEL", "ERROR-SENTINEL", "RESPONSE-SENTINEL",
		"INLINE-IMAGE-SENTINEL", "IMAGE-DATA-SENTINEL", "DETAILS-SENTINEL", "NESTED-", "SYSTEM-SENTINEL", "SYSTEM-CONTENT-SENTINEL", "SYSTEM-BLOCK-SENTINEL", "TOOLDECL-SENTINEL", "CUSTOM-ROLE-SENTINEL", "BRANCH-SUMMARY-SENTINEL",
		"COMPACTION-ROLE-SENTINEL", "UNKNOWN-ROLE-SENTINEL", "CUSTOM-ENTRY-SENTINEL", "COMPACTION-ENTRY-SENTINEL", "BRANCH-ENTRY-SENTINEL", "CONTEXT-EDIT-SENTINEL",
		"CUSTOM-DATA-SENTINEL", "LABEL-SENTINEL", "NAME-SENTINEL", "USAGE-ENTRY-SENTINEL", "MODEL-SENTINEL", "HIDDEN-"} {
		if strings.Contains(string(out), banned) {
			t.Fatalf("output contains %q: %s", banned, out)
		}
	}
	if got := strings.Join(turnsOf(p), ","); got != "answer-a,with extras,,typed,," {
		t.Fatalf("turns %q page %+v", got, p)
	}
	for _, shown := range []string{"tool out", "shown-output", "included-false"} {
		if !strings.Contains(string(out), shown) {
			t.Fatalf("%q missing: %s", shown, out)
		}
	}
	if p.Degraded || p.Skipped != 0 || len(p.Turns) != 6 {
		t.Fatalf("page %+v", p)
	}
}

func TestTranscriptPiToolRecords(t *testing.T) {
	src := piSource(
		piAssistant(1, m{"type": "toolCall", "id": "c1", "name": "bash", "arguments": m{"command": "ls -la"}}, m{"type": "toolCall", "id": "c2", "arguments": m{"x": 1}}),
		piResult(2, "file-a\nfile-b"),
		piEntry(3, m{"role": "toolResult", "toolCallId": "c2", "toolName": "x", "isError": true, "content": []m{{"type": "text", "text": "boom"}}}),
		piEntry(4, m{"role": "toolResult", "toolCallId": "c3", "toolName": "x", "content": []m{{"type": "image", "data": "IMG", "mimeType": "image/png"}}}),
	)
	p, err := piReader(t, src).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Turns) != 3 || p.Turns[0].Role != "assistant" || p.Turns[0].Text != "" ||
		!strings.Contains(p.Turns[0].ToolSummary, "bash") || !strings.Contains(p.Turns[0].ToolSummary, "ls -la") || !strings.Contains(p.Turns[0].ToolSummary, "tool ") {
		t.Fatalf("calls: %+v", p.Turns)
	}
	if p.Turns[1].Role != "tool" || !strings.Contains(p.Turns[1].ToolSummary, "result (13 bytes)") || !strings.Contains(p.Turns[1].ToolSummary, "file-a") {
		t.Fatalf("result: %+v", p.Turns[1])
	}
	if !strings.Contains(p.Turns[2].ToolSummary, "boom") || strings.Contains(p.Turns[2].ToolSummary, "IMG") {
		t.Fatalf("error result: %+v", p.Turns[2])
	}
}

func TestTranscriptPiPageCapsAndClips(t *testing.T) {
	src := piSource()
	for i := 0; i < 120; i++ {
		src.append(piUser(i+1, fmt.Sprintf("turn-%03d", i)))
	}
	p, err := piReader(t, src).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Turns) != MaxPageTurns || p.Turns[0].Text != "turn-070" || p.Older == "" {
		t.Fatalf("turn cap: %d %q", len(p.Turns), p.Turns[0].Text)
	}
	big := piSource()
	for i := 0; i < 10; i++ {
		big.append(piSay(i+1, repeat("a", 30<<10)))
	}
	bp, err := piReader(t, big).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(bp)
	if len(raw) > MaxPageBytes || len(bp.Turns) != 2 {
		t.Fatalf("page bytes %d turns %d", len(raw), len(bp.Turns))
	}
	long := piSource(piSay(1, repeat("é", 40<<10)))
	lp, _ := piReader(t, long).Tail(context.Background())
	if tn := lp.Turns[0]; len(tn.Text) > MaxTurnTextBytes || !tn.Truncated || !strings.HasSuffix(tn.Text, TruncationMarker) {
		t.Fatalf("turn cap: %d %v", len(tn.Text), tn.Truncated)
	}
	body := "HEAD-" + repeat("x", 50000) + "-TAIL"
	rp, _ := piReader(t, piSource(piResult(1, body))).Tail(context.Background())
	s := rp.Turns[0].ToolSummary
	if !strings.Contains(s, "HEAD-") || !strings.Contains(s, "-TAIL") || !strings.Contains(s, "bytes omitted") || len(s) > 2*ToolEdgeBytes+200 {
		t.Fatalf("collapse: len %d", len(s))
	}
	// An oversized line is skipped and counted, not decoded.
	skip := piSource(piUser(1, "before"), piUser(2, repeat("z", maxLineBytes+10)), piUser(3, "after"))
	sp, err := piReader(t, skip).Tail(context.Background())
	if err != nil || sp.Skipped != 1 || strings.Join(turnsOf(sp), ",") != "before,after" {
		t.Fatalf("oversize: %+v %v", sp, err)
	}
}

func TestTranscriptPiRedactsPlantedSecrets(t *testing.T) {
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
	src := piSource()
	for i, s := range secrets {
		src.append(piSay(i+1, "before "+s+" after"))
		src.append(piUser(i+100, "user typed "+s))
	}
	// A secret that straddles the 32 KB cut must not survive as a fragment.
	src.append(piSay(20, repeat("a", MaxTurnTextBytes-len(TruncationMarker)-10)+secrets[0]+" tail"))
	src.append(piResult(30, "out "+secrets[1]))
	src.append(piAssistant(31, m{"type": "toolCall", "id": "c", "name": "bash", "arguments": m{"command": "curl -H '" + secrets[2] + "'"}}))
	// A direct user command and its output are redacted too.
	src.append(piEntry(32, m{"role": "bashExecution", "command": "echo " + secrets[0], "output": secrets[4], "exitCode": 0}))
	r := piReader(t, src)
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

func TestTranscriptPiRedactsQuotedToolCallSecrets(t *testing.T) {
	commands := []string{
		`export DB_PASSWORD="planted-pw-123"`,
		`curl -d '{"password":"planted-pw-456"}' https://x.example`,
	}
	src := piSource()
	for i, c := range commands {
		src.append(piAssistant(i*10+1, m{"type": "toolCall", "id": "c", "name": "bash", "arguments": m{"command": c}}))
		src.append(piResult(i*10+2, "ran: "+c))
		src.append(piAssistant(i*10+3, m{"type": "toolCall", "id": "c", "name": "env", "arguments": m{"password": "planted-pw-789", "auth": "planted-key-zzz", "nested": []m{{"api_token": "planted-pw-000"}}}}))
		src.append(piResult(i*10+4, jsonString(m{"output": c, "auth": "planted-key-zzz"})))
	}
	p, err := piReader(t, src).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(p)
	for _, frag := range []string{"planted-pw-123", "planted-pw-456", "planted-pw-789", "planted-pw-000", "planted-key-zzz"} {
		if strings.Contains(string(raw), frag) {
			t.Fatalf("leaked %q: %s", frag, raw)
		}
	}
	if len(p.Turns) != 8 || !strings.Contains(p.Turns[0].ToolSummary, "bash") || !strings.Contains(p.Turns[1].ToolSummary, "result") {
		t.Fatalf("tool summaries were dropped instead of redacted: %d turns", len(p.Turns))
	}
}

func TestTranscriptPiRedactsBeforeClipping(t *testing.T) {
	secret := "ghp_" + repeat("aB3dE5gH7", 4)
	call := repeat("c", maxToolCallBytes-len(TruncationMarker)-10) + secret
	head := repeat("h", ToolEdgeBytes-10) + secret + repeat("m", 20000)
	tail := secret + repeat("y", ToolEdgeBytes-30)
	src := piSource(
		piAssistant(1, m{"type": "toolCall", "id": "c", "name": "bash", "arguments": call}),
		piResult(2, head+tail),
		piSay(3, repeat("a", MaxTurnTextBytes-len(TruncationMarker)-10)+secret+repeat("z", 20000)),
	)
	p, err := piReader(t, src).Tail(context.Background())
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

func TestTranscriptPiUnknownSchemaDegrades(t *testing.T) {
	// The schema version is in the header only. A version other than 3, no
	// version (the legacy linear format), a version that is not a number and a
	// first line that is not a session header all degrade, and the turns that
	// still parse are returned. The raw text is never echoed.
	for name, head := range map[string]string{
		"v1 (absent)": piHeader(nil),
		"v2":          piHeader(2),
		"future":      piHeader(987654321),
		"fraction":    piHeader(3.5),
		"string":      piHeader("3-secret-schema-name"),
		"not header":  jsonLine(m{"type": "message", "id": "00000001", "message": m{"role": "user", "content": "hi"}}),
	} {
		src := &memSource{}
		src.append(head)
		src.append(piUser(1, "still readable"))
		p, err := piReader(t, src).Tail(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(p)
		if !p.Degraded || p.DegradedReason != ReasonVersion || !strings.Contains(string(raw), "still readable") {
			t.Fatalf("%s not degraded: %s", name, raw)
		}
		for _, echoed := range []string{"secret-schema-name", "987654321"} {
			if strings.Contains(string(raw), echoed) {
				t.Fatalf("%s: raw schema %q echoed: %s", name, echoed, raw)
			}
		}
		idx, err := piReader(t, src).Summary(context.Background())
		if err != nil || !idx.Degraded || idx.DegradedWhy != ReasonVersion {
			t.Fatalf("%s: index not degraded: %+v %v", name, idx, err)
		}
		// The verdict holds for forward paging too.
		np, err := piReader(t, src).After(context.Background(), encodeCursor("pi", testID, cursor{}))
		if err != nil || !np.Degraded {
			t.Fatalf("%s: after not degraded: %+v %v", name, np, err)
		}
	}
	// The supported header is not degraded, and a header that is not complete
	// JSON yet is no verdict.
	ok := piSource(piUser(1, "fine"))
	if op, _ := piReader(t, ok).Tail(context.Background()); op.Degraded {
		t.Fatalf("supported version degraded: %+v", op)
	}
	partial := &memSource{}
	partial.append(`{"type":"session","vers`)
	if pp, _ := piReader(t, partial).Tail(context.Background()); pp.Degraded {
		t.Fatalf("a header still being written degraded: %+v", pp)
	}
	// A recognized entry with an unrecognized shape is degraded, not dropped silently.
	for _, line := range []string{
		piEntry(1, m{"role": "assistant", "content": 42}),
		piEntry(1, m{"role": "user", "content": 42}),
		piEntry(1, m{"role": "toolResult", "content": 42, "toolName": "x"}),
		jsonLine(m{"type": "message", "id": "x", "message": nil}),
		piEntry(1, m{"role": "bashExecution", "command": 7, "output": "x"}),
	} {
		bad := piSource(line)
		bp, err := piReader(t, bad).Tail(context.Background())
		if err != nil || !bp.Degraded || bp.DegradedReason != ReasonShape || bp.Skipped < 1 || len(bp.Turns) != 0 {
			t.Fatalf("shape: %+v %v for %s", bp, err, line)
		}
	}
	// A complete line that does not decode could be a message, so it degrades
	// the page instead of vanishing: plain junk, a value that is not an object,
	// and a message nested past the decoder's depth limit. The turns around it
	// are still returned and the raw line is never echoed.
	deep := `{"type":"message","id":"x","message":` + strings.Repeat("[", 10001) + strings.Repeat("]", 10001) + `}`
	for name, bad := range map[string]string{
		"junk":       "not json SECRET-JUNK",
		"not object": `["SECRET-JUNK"]`,
		"too deep":   deep,
	} {
		src := piSource(bad+"\n", piUser(1, "fine"))
		jp, err := piReader(t, src).Tail(context.Background())
		raw, _ := json.Marshal(jp)
		if err != nil || !jp.Degraded || jp.DegradedReason != ReasonShape || jp.Skipped < 1 || strings.Join(turnsOf(jp), ",") != "fine" {
			t.Fatalf("%s line not degraded: %s %v", name, raw, err)
		}
		if strings.Contains(string(raw), "SECRET-JUNK") {
			t.Fatalf("%s line echoed: %s", name, raw)
		}
	}
	// A blank line is not a record.
	blank := piSource("  \n", piUser(1, "fine"))
	if bp, _ := piReader(t, blank).Tail(context.Background()); bp.Degraded || strings.Join(turnsOf(bp), ",") != "fine" {
		t.Fatalf("blank line degraded: %+v", bp)
	}
}

func TestTranscriptPiCursorsRoundTrip(t *testing.T) {
	src := piSource()
	for i := 0; i < 60; i++ {
		src.append(piUser(i+1, fmt.Sprintf("turn-%02d", i)))
	}
	r := piReader(t, src)
	p, err := r.Tail(context.Background())
	if err != nil || len(p.Turns) != 50 || p.Newer == "" {
		t.Fatalf("tail: %+v %v", p, err)
	}
	src.append(piUser(100, "later"))
	np, err := r.After(context.Background(), p.Newer)
	if err != nil || strings.Join(turnsOf(np), ",") != "later" {
		t.Fatalf("after: %+v %v", np, err)
	}
	op, err := r.Before(context.Background(), p.Older)
	if err != nil || len(op.Turns) != 10 || !op.StartReached {
		t.Fatalf("before: %+v %v", op, err)
	}
	// A cursor from another harness's reader is refused.
	if _, err := newTestReader(t, "qwen", src).Before(context.Background(), p.Older); err == nil {
		t.Fatal("a pi cursor was accepted by a qwen reader")
	}
}

// String returns the bytes appended so far, for writing a fixture file.
func (m *memSource) String() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return string(m.b)
}
