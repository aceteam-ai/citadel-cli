package sessiontranscript

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"
)

func newTestReader(t *testing.T, harness string, src Source) *Reader {
	t.Helper()
	r, err := NewReader(harness, testID, src)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestTranscriptClaudeNormalizesAndExcludesReasoning(t *testing.T) {
	src := &memSource{}
	src.append(jsonLine(m{"type": "summary", "summary": "metadata is ignored"}))
	src.append(claudeText(1, "user", "first question"))
	src.append(jsonLine(m{"type": "assistant", "uuid": "u2", "timestamp": stamp(2), "version": "2.1.332",
		"message": m{"id": "msg-2", "role": "assistant", "content": []m{
			{"type": "thinking", "thinking": "PLANTED-REASONING-SENTINEL", "signature": "PLANTED-SIGNATURE"},
			{"type": "redacted_thinking", "data": "PLANTED-REDACTED-THINKING"},
			{"type": "text", "text": "visible answer"},
			{"type": "tool_use", "id": "tu1", "name": "Bash", "input": m{"command": "ls -la"}},
		}}}))
	src.append(jsonLine(m{"type": "user", "uuid": "u3", "timestamp": stamp(3), "version": "2.1.332",
		"message": m{"role": "user", "content": []m{{"type": "tool_result", "tool_use_id": "tu1", "content": "file-a\nfile-b"}}}}))
	src.append(jsonLine(m{"type": "assistant", "isSidechain": true, "timestamp": stamp(4), "version": "2.1.332",
		"message": m{"role": "assistant", "content": []m{{"type": "text", "text": "sidechain-sentinel"}}}}))
	src.append(jsonLine(m{"type": "user", "isMeta": true, "timestamp": stamp(5), "version": "2.1.332",
		"message": m{"role": "user", "content": "meta-sentinel"}}))
	src.append(jsonLine(m{"type": "assistant", "timestamp": stamp(6), "version": "2.1.332",
		"message": m{"id": "msg-6", "role": "assistant", "content": []m{{"type": "thinking", "thinking": "only thinking"}}}}))
	p, err := newTestReader(t, "claude", src).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(p)
	for _, banned := range []string{"PLANTED-REASONING-SENTINEL", "PLANTED-SIGNATURE", "PLANTED-REDACTED-THINKING", "only thinking", "sidechain-sentinel", "meta-sentinel", "metadata is ignored"} {
		if strings.Contains(string(raw), banned) {
			t.Fatalf("output contains %q: %s", banned, raw)
		}
	}
	if len(p.Turns) != 3 || p.Degraded || !p.StartReached {
		t.Fatalf("unexpected page: %+v", p)
	}
	if p.Turns[0].Role != "user" || p.Turns[0].Text != "first question" || p.Turns[0].Time != stamp(1) {
		t.Fatalf("turn 0: %+v", p.Turns[0])
	}
	if p.Turns[1].Role != "assistant" || p.Turns[1].Text != "visible answer" || !strings.Contains(p.Turns[1].ToolSummary, "Bash") || p.Turns[1].HarnessMessageID != "msg-2" {
		t.Fatalf("turn 1: %+v", p.Turns[1])
	}
	if p.Turns[2].Role != "tool" || !strings.Contains(p.Turns[2].ToolSummary, "result (13 bytes)") {
		t.Fatalf("turn 2: %+v", p.Turns[2])
	}
	if p.AdapterVersion != "claude/1" {
		t.Fatal("adapter version tag missing")
	}
}

func TestTranscriptCodexNormalizesAndExcludesReasoning(t *testing.T) {
	src := &memSource{}
	src.append(codexHead("0.158.0"))
	src.append(codexMsg(1, "user", "<environment_context>cwd and shell</environment_context>"))
	src.append(codexMsg(2, "developer", "developer-instructions-sentinel"))
	src.append(codexMsg(3, "user", "codex question"))
	src.append(jsonLine(m{"timestamp": stamp(4), "type": "response_item", "payload": m{"type": "reasoning", "summary": []m{{"type": "summary_text", "text": "PLANTED-CODEX-REASONING"}}, "encrypted_content": "PLANTED-ENCRYPTED"}}))
	src.append(jsonLine(m{"timestamp": stamp(4), "type": "event_msg", "payload": m{"type": "agent_reasoning", "text": "PLANTED-EVENT-REASONING"}}))
	src.append(jsonLine(m{"timestamp": stamp(4), "type": "event_msg", "payload": m{"type": "user_message", "message": "mirror-sentinel"}}))
	src.append(jsonLine(m{"timestamp": stamp(5), "type": "response_item", "payload": m{"type": "function_call", "name": "shell", "arguments": `{"command":["ls"]}`, "call_id": "call-1"}}))
	src.append(jsonLine(m{"timestamp": stamp(6), "type": "response_item", "payload": m{"type": "function_call_output", "call_id": "call-1", "output": "listing"}}))
	src.append(codexMsg(7, "assistant", "codex answer"))
	p, err := newTestReader(t, "codex", src).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(p)
	for _, banned := range []string{"PLANTED-CODEX-REASONING", "PLANTED-ENCRYPTED", "PLANTED-EVENT-REASONING", "mirror-sentinel", "developer-instructions-sentinel", "cwd and shell"} {
		if strings.Contains(string(raw), banned) {
			t.Fatalf("output contains %q: %s", banned, raw)
		}
	}
	roles := []string{}
	for _, tn := range p.Turns {
		roles = append(roles, tn.Role)
	}
	if strings.Join(roles, ",") != "user,assistant,tool,assistant" || p.Degraded {
		t.Fatalf("roles %v page %+v", roles, p)
	}
	if !strings.Contains(p.Turns[1].ToolSummary, "shell") || p.AdapterVersion != "codex/1" {
		t.Fatalf("tool summary %+v", p.Turns[1])
	}
}

func TestTranscriptPageCapsTurnsAndBytes(t *testing.T) {
	src := &memSource{}
	for i := 0; i < 120; i++ {
		src.append(claudeText(i, "user", fmt.Sprintf("turn-%03d", i)))
	}
	r := newTestReader(t, "claude", src)
	p, err := r.Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Turns) != MaxPageTurns || p.Turns[len(p.Turns)-1].Text != "turn-119" || p.Turns[0].Text != "turn-070" || p.Older == "" {
		t.Fatalf("turn cap: %d %q", len(p.Turns), p.Turns[0].Text)
	}
	// Large turns: the 64 KB page cap applies to the marshaled page.
	big := &memSource{}
	for i := 0; i < 10; i++ {
		big.append(claudeText(i, "assistant", repeat("a", 30<<10)))
	}
	bp, err := newTestReader(t, "claude", big).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(bp)
	if len(raw) > MaxPageBytes || len(bp.Turns) != 2 || bp.Older == "" {
		t.Fatalf("page bytes %d turns %d", len(raw), len(bp.Turns))
	}
	// JSON escaping can multiply size; the cap still holds on the wire.
	esc := &memSource{}
	for i := 0; i < 5; i++ {
		esc.append(claudeText(i, "assistant", repeat("\"\\\n", 12<<10)))
	}
	ep, err := newTestReader(t, "claude", esc).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(ep)
	if len(raw) > MaxPageBytes || len(ep.Turns) == 0 {
		t.Fatalf("escaped page bytes %d turns %d", len(raw), len(ep.Turns))
	}
}

func TestTranscriptTurnTextCapIsFlagged(t *testing.T) {
	src := &memSource{}
	src.append(claudeText(1, "assistant", repeat("é", 40<<10)))
	p, err := newTestReader(t, "claude", src).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	tn := p.Turns[0]
	if len(tn.Text) > MaxTurnTextBytes || !tn.Truncated || !p.Truncated || !strings.HasSuffix(tn.Text, TruncationMarker) || !utf8.ValidString(tn.Text) {
		t.Fatalf("len %d truncated %v valid %v", len(tn.Text), tn.Truncated, utf8.ValidString(tn.Text))
	}
	short := &memSource{}
	short.append(claudeText(1, "assistant", "short"))
	sp, _ := newTestReader(t, "claude", short).Tail(context.Background())
	if sp.Turns[0].Truncated || sp.Truncated {
		t.Fatal("untruncated turn flagged")
	}
}

func TestTranscriptToolResultsCollapse(t *testing.T) {
	body := "HEAD-" + repeat("x", 50000) + "-TAIL"
	src := &memSource{}
	src.append(jsonLine(m{"type": "user", "timestamp": stamp(1), "version": "2.1.332",
		"message": m{"role": "user", "content": []m{{"type": "tool_result", "tool_use_id": "t", "content": body}}}}))
	p, err := newTestReader(t, "claude", src).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	s := p.Turns[0].ToolSummary
	if !strings.Contains(s, "HEAD-") || !strings.Contains(s, "-TAIL") || !strings.Contains(s, fmt.Sprintf("result (%d bytes)", len(body))) ||
		!strings.Contains(s, "bytes omitted") || len(s) > 2*ToolEdgeBytes+200 {
		t.Fatalf("collapse: len %d %.80q", len(s), s)
	}
	if strings.Count(s, "x") > 2*ToolEdgeBytes {
		t.Fatal("middle of the result was kept")
	}
}

func TestTranscriptRedactsPlantedSecrets(t *testing.T) {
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
	// A secret that straddles the 32 KB cut must not survive as a fragment.
	straddle := repeat("a", MaxTurnTextBytes-len(TruncationMarker)-10) + secrets[0] + " tail"
	for i, s := range secrets {
		src.append(claudeText(i, "assistant", "before "+s+" after"))
	}
	src.append(claudeText(20, "assistant", straddle))
	src.append(jsonLine(m{"type": "user", "timestamp": stamp(30), "version": "2.1.332",
		"message": m{"role": "user", "content": []m{{"type": "tool_result", "tool_use_id": "t", "content": "out " + secrets[1]}}}}))
	src.append(jsonLine(m{"type": "assistant", "timestamp": stamp(31), "version": "2.1.332",
		"message": m{"role": "assistant", "content": []m{{"type": "tool_use", "name": "Bash", "input": m{"command": "curl -H '" + secrets[2] + "'"}}}}}))
	r := newTestReader(t, "claude", src)
	var all []Page
	cursor := ""
	for {
		p, err := r.Before(context.Background(), cursor)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, p)
		if p.Older == "" {
			break
		}
		cursor = p.Older
	}
	raw, _ := json.Marshal(all)
	for _, f := range frags {
		if strings.Contains(string(raw), f) {
			t.Fatalf("secret fragment %q leaked", f)
		}
	}
	if strings.Contains(string(raw), "ghp_aB3") {
		t.Fatal("straddling secret leaked a prefix")
	}
	if !strings.Contains(string(raw), "[redacted]") {
		t.Fatal("no redaction marker")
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

func TestTranscriptCursorRoundTripWithGrowth(t *testing.T) {
	src := &memSource{}
	for i := 0; i < 120; i++ {
		src.append(claudeText(i, "user", fmt.Sprintf("turn-%03d", i)))
	}
	r := newTestReader(t, "claude", src)
	first, err := r.Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// The file grows between pages, including a line that is still being written.
	for i := 120; i < 127; i++ {
		src.append(claudeText(i, "user", fmt.Sprintf("turn-%03d", i)))
	}
	partial := claudeText(127, "user", "turn-127")
	src.append(partial[:len(partial)/2])

	seen := map[string]int{}
	for _, tn := range first.Turns {
		seen[tn.Text]++
	}
	fwd, err := r.After(context.Background(), first.Newer)
	if err != nil {
		t.Fatal(err)
	}
	if len(fwd.Turns) != 7 || fwd.Turns[0].Text != "turn-120" || fwd.Turns[6].Text != "turn-126" {
		t.Fatalf("forward: %v", turnsOf(fwd))
	}
	for _, tn := range fwd.Turns {
		seen[tn.Text]++
	}
	// Completing the torn line makes it available exactly once.
	src.append(partial[len(partial)/2:])
	again, err := r.After(context.Background(), fwd.Newer)
	if err != nil || len(again.Turns) != 1 || again.Turns[0].Text != "turn-127" {
		t.Fatalf("completed line: %v %v", turnsOf(again), err)
	}
	seen["turn-127"]++
	none, err := r.After(context.Background(), again.Newer)
	if err != nil || len(none.Turns) != 0 {
		t.Fatalf("repeat read returned %v", turnsOf(none))
	}
	cursor := first.Older
	for cursor != "" {
		p, err := r.Before(context.Background(), cursor)
		if err != nil {
			t.Fatal(err)
		}
		for _, tn := range p.Turns {
			seen[tn.Text]++
		}
		cursor = p.Older
	}
	for i := 0; i < 128; i++ {
		if n := seen[fmt.Sprintf("turn-%03d", i)]; n != 1 {
			t.Fatalf("turn-%03d seen %d times", i, n)
		}
	}
	if len(seen) != 128 {
		t.Fatalf("saw %d distinct turns", len(seen))
	}
}

func TestTranscriptIncompleteFinalLineIsWithheld(t *testing.T) {
	src := &memSource{}
	src.append(claudeText(1, "user", "complete"))
	whole := claudeText(2, "assistant", "unfinished")
	src.append(whole[:len(whole)-1]) // a full JSON object, but no newline yet
	r := newTestReader(t, "claude", src)
	p, err := r.Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Turns) != 1 || p.Turns[0].Text != "complete" {
		t.Fatalf("incomplete line returned: %v", turnsOf(p))
	}
	src.append("\n")
	f, err := r.After(context.Background(), p.Newer)
	if err != nil || len(f.Turns) != 1 || f.Turns[0].Text != "unfinished" {
		t.Fatalf("after completion: %v %v", turnsOf(f), err)
	}
	// A file with no complete line at all yields nothing and no error.
	empty := &memSource{}
	empty.append(`{"type":"user"`)
	ep, err := newTestReader(t, "claude", empty).Tail(context.Background())
	if err != nil || len(ep.Turns) != 0 {
		t.Fatalf("no complete line: %v %v", ep, err)
	}
}

func TestTranscriptHugeFileIsReadFromTheTail(t *testing.T) {
	const size = int64(2) << 30
	var tail []byte
	for i := 0; i < 200; i++ {
		tail = append(tail, claudeText(i, "assistant", fmt.Sprintf("tail-%03d", i))...)
	}
	src := &layoutSource{size: size, segs: []layoutSeg{{at: size - int64(len(tail)), data: tail}}}
	r := newTestReader(t, "claude", src)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	p, err := r.Tail(context.Background())
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Turns) != MaxPageTurns || p.Turns[49].Text != "tail-199" {
		t.Fatalf("turns %d", len(p.Turns))
	}
	if src.read > 1<<20 || src.max > chunkBytes {
		t.Fatalf("read %d bytes (largest read %d) of a %d byte file", src.read, src.max, size)
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 16<<20 {
		t.Fatalf("allocated %d bytes", alloc)
	}
	idx, err := r.Summary(context.Background())
	if err != nil || idx.Bytes != size || idx.TurnsExact || idx.Turns == 0 {
		t.Fatalf("summary %+v %v", idx, err)
	}
}

func TestTranscriptPagingCrossesAHoleWithinBudget(t *testing.T) {
	// 20 turns, a 100 MB run with no newline (one enormous line), 20 turns.
	var older, newer []byte
	for i := 0; i < 20; i++ {
		older = append(older, claudeText(i, "user", fmt.Sprintf("old-%02d", i))...)
	}
	for i := 20; i < 40; i++ {
		newer = append(newer, claudeText(i, "user", fmt.Sprintf("new-%02d", i))...)
	}
	hole := int64(100 << 20)
	size := int64(len(older)) + hole + int64(len(newer))
	src := &layoutSource{size: size, segs: []layoutSeg{{0, older}, {int64(len(older)) + hole, newer}}}
	// Close the oversized line with a newline right before the newer turns.
	src.segs = append(src.segs, layoutSeg{int64(len(older)) + hole - 1, []byte("\n")})
	r := newTestReader(t, "claude", src)
	r.readBudget = 8 << 20
	seen := map[string]int{}
	cursor, pages := "", 0
	for {
		before := src.read
		p, err := r.Before(context.Background(), cursor)
		if err != nil {
			t.Fatal(err)
		}
		if got := src.read - before; got > r.readBudget+chunkBytes {
			t.Fatalf("page read %d bytes", got)
		}
		for _, tn := range p.Turns {
			seen[tn.Text]++
		}
		if p.Older == "" && !p.StartReached {
			t.Fatalf("stalled: %+v", p)
		}
		pages++
		if p.Older == "" {
			break
		}
		if pages > 60 {
			t.Fatal("did not converge")
		}
		cursor = p.Older
	}
	if len(seen) != 40 {
		t.Fatalf("saw %d turns", len(seen))
	}
	for k, n := range seen {
		if n != 1 {
			t.Fatalf("%s seen %d", k, n)
		}
	}
	if pages < 10 {
		t.Fatalf("hole crossed in %d pages; the budget was not applied", pages)
	}
}

func TestTranscriptOversizedLineIsSkippedAndCounted(t *testing.T) {
	src := &memSource{}
	src.append(claudeText(1, "user", "before"))
	src.append(claudeText(2, "assistant", repeat("x", maxLineBytes+1000)))
	src.append(claudeText(3, "user", "after"))
	p, err := newTestReader(t, "claude", src).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(turnsOf(p), ",") != "before,after" || p.Skipped != 1 {
		t.Fatalf("turns %v skipped %d", turnsOf(p), p.Skipped)
	}
}

func TestTranscriptUnknownSchemaVersionDegrades(t *testing.T) {
	claude := &memSource{}
	claude.append(jsonLine(m{"type": "user", "timestamp": stamp(1), "version": "99.7.1-secret-schema-name",
		"message": m{"role": "user", "content": "still readable"}}))
	cp, err := newTestReader(t, "claude", claude).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	codex := &memSource{}
	codex.append(codexHead("77.8.9-raw-schema"))
	codex.append(codexMsg(1, "user", "codex readable"))
	xp, err := newTestReader(t, "codex", codex).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []Page{cp, xp} {
		raw, _ := json.Marshal(p)
		if !p.Degraded || p.DegradedReason != ReasonVersion || len(p.Turns) != 1 {
			t.Fatalf("not degraded: %s", raw)
		}
		for _, echoed := range []string{"99.7.1", "secret-schema-name", "77.8.9", "raw-schema"} {
			if strings.Contains(string(raw), echoed) {
				t.Fatalf("raw schema %q echoed: %s", echoed, raw)
			}
		}
	}
	idx, err := newTestReader(t, "codex", codex).Summary(context.Background())
	if err != nil || !idx.Degraded {
		t.Fatalf("index not degraded: %+v %v", idx, err)
	}
	// A recognized line type with an unrecognized shape is degraded, not dropped silently.
	bad := &memSource{}
	bad.append(jsonLine(m{"type": "assistant", "message": m{"role": "assistant", "content": 42}}))
	bp, err := newTestReader(t, "claude", bad).Tail(context.Background())
	if err != nil || !bp.Degraded || bp.DegradedReason != ReasonShape || bp.Skipped != 1 {
		t.Fatalf("shape: %+v %v", bp, err)
	}
	// Supported versions are not degraded.
	ok := &memSource{}
	ok.append(codexHead("0.158.0"))
	ok.append(codexMsg(1, "user", "fine"))
	op, _ := newTestReader(t, "codex", ok).Tail(context.Background())
	if op.Degraded {
		t.Fatal("supported version degraded")
	}
}

func TestTranscriptCursorIsBoundAndValidated(t *testing.T) {
	src := &memSource{}
	for i := 0; i < 80; i++ {
		src.append(claudeText(i, "user", fmt.Sprintf("t%d", i)))
	}
	r := newTestReader(t, "claude", src)
	p, _ := r.Tail(context.Background())
	if p.Older == "" {
		t.Fatal("expected a cursor")
	}
	other, _ := NewReader("claude", testOtherID, src)
	if _, err := other.Before(context.Background(), p.Older); err != ErrCursor {
		t.Fatalf("cursor accepted for another session: %v", err)
	}
	if _, err := r.Before(context.Background(), p.Older+"0"); err != ErrCursor {
		t.Fatalf("tampered cursor: %v", err)
	}
	if _, err := r.Before(context.Background(), "garbage"); err != ErrCursor {
		t.Fatalf("garbage cursor: %v", err)
	}
	// A cursor that is not at a line boundary is refused, and so is one past the end.
	mid := encodeCursor("claude", testID, cursor{off: 17})
	if _, err := r.Before(context.Background(), mid); err != ErrCursor {
		t.Fatalf("mid-line cursor: %v", err)
	}
	size, _ := src.Size()
	past := encodeCursor("claude", testID, cursor{off: size + 5})
	if _, err := r.Before(context.Background(), past); err != ErrCursor {
		t.Fatalf("cursor past end: %v", err)
	}
	if _, err := r.After(context.Background(), mid); err != ErrCursor {
		t.Fatalf("mid-line forward cursor: %v", err)
	}
}

func TestTranscriptIndexSummaryAndDigest(t *testing.T) {
	src := &memSource{}
	for i := 0; i < 7; i++ {
		src.append(claudeText(i, "user", fmt.Sprintf("turn %d", i)))
	}
	secret := "ghp_" + repeat("q9Wx", 9)
	src.append(claudeText(8, "assistant", "line one\n\tline two "+secret+" "+repeat("word ", 200)))
	r := newTestReader(t, "claude", src)
	idx, err := r.Summary(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	size, _ := src.Size()
	if idx.Turns != 8 || !idx.TurnsExact || idx.Bytes != size || idx.LastTurnAt != stamp(8) || idx.AdapterVersion != "claude/1" {
		t.Fatalf("index %+v", idx)
	}
	if n := len([]rune(idx.Digest)); n == 0 || n > DigestRunes || strings.Contains(idx.Digest, "ghp_") || strings.ContainsAny(idx.Digest, "\n\t") {
		t.Fatalf("digest %d runes: %q", n, idx.Digest)
	}
	if got := Digest("x" + secret); strings.Contains(got, "q9Wx") {
		t.Fatalf("digest leaked: %q", got)
	}
}

func TestTranscriptPackageHasNoLoggerOrPrinter(t *testing.T) {
	// The reader must be incapable of writing transcript text to a log.
	files, err := filepathGlobGo()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		for _, banned := range []string{`"log"`, `"log/slog"`, "internal/clilog", "fmt.Print", "fmt.Fprint", "os.Stderr", "os.Stdout"} {
			if strings.Contains(f.src, banned) {
				t.Fatalf("%s uses %s", f.name, banned)
			}
		}
		// The print and println builtins write to stderr.
		if builtinPrint.MatchString(f.src) {
			t.Fatalf("%s calls a print builtin", f.name)
		}
	}
}

func TestTranscriptForwardPageSkipsOversizedLine(t *testing.T) {
	src := &memSource{}
	src.append(claudeText(1, "user", "before"))
	first, err := newTestReader(t, "claude", src).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	src.append(claudeText(2, "assistant", repeat("x", maxLineBytes+1000)))
	src.append(claudeText(3, "user", "after"))
	p, err := newTestReader(t, "claude", src).After(context.Background(), first.Newer)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(turnsOf(p), ",") != "after" || p.Skipped != 1 {
		t.Fatalf("turns %v skipped %d", turnsOf(p), p.Skipped)
	}
}

var builtinPrint = regexp.MustCompile(`(^|[^\w.])print(ln)?\(`)

func TestTranscriptBuiltinPrintBanPattern(t *testing.T) {
	for _, bad := range []string{"\tprintln(x)", "print(x)", "a; print(y)"} {
		if !builtinPrint.MatchString(bad) {
			t.Fatalf("%q not matched", bad)
		}
	}
	for _, ok := range []string{"fmt.Sprintf(x)", "Sprint(x)", "r.fingerprint(x)", "marshaledPrint(x)"} {
		if builtinPrint.MatchString(ok) {
			t.Fatalf("%q matched", ok)
		}
	}
}

// Quoted credential values reach transcripts through shell commands. In a
// tool call they are JSON-escaped (\"), which text patterns cannot see through,
// so calls and results are redacted on the decoded value.
func TestTranscriptRedactsQuotedToolCallSecrets(t *testing.T) {
	commands := []string{
		`export DB_PASSWORD="planted-pw-123"`,
		`curl -d '{"password":"planted-pw-456"}' https://x.example`,
		`export DB_PASSWORD="planted-pw-123"; curl -d '{"password":"planted-pw-456"}'`,
	}
	check := func(name string, p Page) {
		t.Helper()
		raw, _ := json.Marshal(p)
		for _, frag := range []string{"planted-pw-123", "planted-pw-456", "planted-pw-789", "planted-pw-000", "planted-key-zzz"} {
			if strings.Contains(string(raw), frag) {
				t.Fatalf("%s leaked %q: %s", name, frag, raw)
			}
		}
		if len(p.Turns) == 0 {
			t.Fatalf("%s: no turns", name)
		}
	}
	claude := &memSource{}
	for i, c := range commands {
		claude.append(jsonLine(m{"type": "assistant", "timestamp": stamp(i), "version": "2.1.332",
			"message": m{"role": "assistant", "content": []m{{"type": "tool_use", "name": "Bash", "input": m{"command": c}}}}}))
		claude.append(jsonLine(m{"type": "user", "timestamp": stamp(i), "version": "2.1.332",
			"message": m{"role": "user", "content": []m{{"type": "tool_result", "tool_use_id": "t", "content": "ran: " + c}}}}))
		// The same value as an input field, and a result that is an encoded document.
		claude.append(jsonLine(m{"type": "assistant", "timestamp": stamp(i), "version": "2.1.332",
			"message": m{"role": "assistant", "content": []m{{"type": "tool_use", "name": "Env", "input": m{"password": "planted-pw-789", "auth": "planted-key-zzz", "nested": []m{{"api_token": "planted-pw-000"}}}}}}}))
		claude.append(jsonLine(m{"type": "user", "timestamp": stamp(i), "version": "2.1.332",
			"message": m{"role": "user", "content": []m{{"type": "tool_result", "tool_use_id": "t", "content": jsonString(m{"output": c})}}}}))
	}
	cp, err := newTestReader(t, "claude", claude).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	check("claude", cp)

	codex := &memSource{}
	codex.append(codexHead("0.158.0"))
	for i, c := range commands {
		codex.append(jsonLine(m{"timestamp": stamp(i), "type": "response_item", "payload": m{"type": "function_call", "name": "shell", "call_id": "c",
			"arguments": jsonString(m{"cmd": []string{"bash", "-lc", c}})}}))
		codex.append(jsonLine(m{"timestamp": stamp(i), "type": "response_item", "payload": m{"type": "function_call", "name": "shell", "call_id": "c",
			"arguments": m{"command": c, "password": "planted-pw-789", "x": m{"api_token": "planted-pw-000"}}}}))
		codex.append(jsonLine(m{"timestamp": stamp(i), "type": "response_item", "payload": m{"type": "function_call", "name": "shell", "call_id": "c",
			"arguments": c}})) // arguments that are plain text, not JSON
		codex.append(jsonLine(m{"timestamp": stamp(i), "type": "response_item", "payload": m{"type": "local_shell_call", "call_id": "c",
			"action": m{"type": "exec", "command": []string{"bash", "-lc", c}}}}))
		codex.append(jsonLine(m{"timestamp": stamp(i), "type": "response_item", "payload": m{"type": "function_call_output", "call_id": "c", "output": jsonString(m{"output": c, "metadata": m{"exit_code": 0}})}}))
		codex.append(jsonLine(m{"timestamp": stamp(i), "type": "response_item", "payload": m{"type": "function_call_output", "call_id": "c", "output": "plain: " + c}}))
	}
	xp, err := newTestReader(t, "codex", codex).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	check("codex", xp)
	if !strings.Contains(xp.Turns[0].ToolSummary, "shell") && !strings.Contains(xp.Turns[len(xp.Turns)-1].ToolSummary, "result") {
		t.Fatal("tool summaries were dropped instead of redacted")
	}
}

func jsonString(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func TestTranscriptRedactsBeforeClippingToolCallsAndResults(t *testing.T) {
	secret := "ghp_" + repeat("aB3dE5gH7", 4) // 40 bytes
	fragment := "aB3dE5gH7aB3"
	var summaries []string
	// A call whose secret straddles the 512 byte display cut.
	call := repeat("c", maxToolCallBytes-len(TruncationMarker)-10) + secret
	// A result whose secret straddles the head cut and one that straddles the tail cut.
	head := repeat("h", ToolEdgeBytes-10) + secret + repeat("m", 20000)
	tail := secret + repeat("y", ToolEdgeBytes-30)
	src := &memSource{}
	src.append(jsonLine(m{"type": "assistant", "timestamp": stamp(1), "version": "2.1.332",
		"message": m{"role": "assistant", "content": []m{{"type": "tool_use", "name": "Bash", "input": call}}}}))
	src.append(jsonLine(m{"type": "user", "timestamp": stamp(2), "version": "2.1.332",
		"message": m{"role": "user", "content": []m{{"type": "tool_result", "tool_use_id": "t", "content": head + tail}}}}))
	// Text longer than a turn, with a secret across its cut.
	src.append(claudeText(3, "assistant", repeat("a", MaxTurnTextBytes-len(TruncationMarker)-10)+secret+repeat("z", 20000)))
	p, err := newTestReader(t, "claude", src).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, tn := range p.Turns {
		summaries = append(summaries, tn.Text+tn.ToolSummary)
	}
	all := strings.Join(summaries, "\n")
	for _, bad := range []string{"ghp_", fragment, "E5gH7aB3dE5"} {
		if strings.Contains(all, bad) {
			t.Fatalf("fragment %q survived a clip", bad)
		}
	}
	if strings.Count(all, "[redacted]") < 4 {
		t.Fatalf("expected each straddling secret replaced whole: %d", strings.Count(all, "[redacted]"))
	}
	if !strings.Contains(all, "bytes omitted") {
		t.Fatal("result was not collapsed")
	}
}

func TestTranscriptDigestRechecksAfterClipping(t *testing.T) {
	old := digestRedact
	defer func() { digestRedact = old }()
	digestRedact = func(s string) string { return s } // the first pass found nothing
	secret := "ghp_" + repeat("aB3dE5gH7", 4)
	if got := Digest("note " + secret); got != withheld {
		t.Fatalf("recheck did not withhold: %q", got)
	}
}

func TestTranscriptForwardBufferIsCapped(t *testing.T) {
	src := &memSource{}
	src.append(claudeText(1, "user", "first"))
	r := newTestReader(t, "claude", src)
	first, err := r.Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// 12 MiB of one unfinished line must not be held in memory.
	for i := 0; i < 12; i++ {
		src.append(repeat("x", 1<<20))
	}
	p, err := r.After(context.Background(), first.Newer)
	if err != nil || len(p.Turns) != 0 {
		t.Fatalf("%v %v", turnsOf(p), err)
	}
	if r.bufHigh > maxLineBytes+chunkBytes {
		t.Fatalf("held %d bytes of one line", r.bufHigh)
	}
	src.append("\n" + claudeText(2, "user", "second"))
	q, err := r.After(context.Background(), p.Newer)
	if err != nil || strings.Join(turnsOf(q), ",") != "second" || q.Skipped != 1 {
		t.Fatalf("%v %v skipped %d", turnsOf(q), err, q.Skipped)
	}
}

func TestTranscriptHostileToolCallsStayCheap(t *testing.T) {
	// Tool calls with megabytes of arguments are shown as a note, not decoded.
	nums := "[" + repeat("123456,", 500000) + "0]" // about 3.5 MB
	src := &memSource{}
	for i := 0; i < 8; i++ {
		src.append(jsonLine(m{"type": "assistant", "timestamp": stamp(i), "version": "2.1.332",
			"message": m{"role": "assistant", "content": []m{{"type": "tool_use", "name": "Big", "input": json.RawMessage(nums)}}}}))
	}
	p, err := newTestReader(t, "claude", src).Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Turns) == 0 || !strings.Contains(p.Turns[0].ToolSummary, "arguments omitted") || strings.Contains(p.Turns[0].ToolSummary, "123456") {
		t.Fatalf("%+v", p.Turns)
	}
}

func TestSetLimitsOnlyLowersCaps(t *testing.T) {
	src := &memSource{}
	for i := 0; i < 80; i++ {
		src.append(claudeText(i, "user", fmt.Sprintf("turn %d %s", i, repeat("a", 2000))))
	}
	r, err := NewReader("claude", testID, src)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][2]int{{0, MaxPageBytes}, {MaxPageTurns + 1, MaxPageBytes}, {10, MaxPageBytes + 1}, {10, MinPageBytes - 1}, {-1, MaxPageBytes}} {
		if r.SetLimits(bad[0], bad[1]) == nil {
			t.Fatalf("limits %v accepted", bad)
		}
	}
	if err := r.SetLimits(7, MaxPageBytes); err != nil {
		t.Fatal(err)
	}
	p, err := r.Tail(context.Background())
	if err != nil || len(p.Turns) != 7 || p.Older == "" {
		t.Fatalf("turn cap: %d turns older=%q err=%v", len(p.Turns), p.Older, err)
	}
	if err := r.SetLimits(MaxPageTurns, 8<<10); err != nil {
		t.Fatal(err)
	}
	p, err = r.Tail(context.Background())
	raw, _ := json.Marshal(p)
	if err != nil || len(p.Turns) == 0 || len(raw) > 8<<10 {
		t.Fatalf("byte cap: %d turns, %d bytes, err=%v", len(p.Turns), len(raw), err)
	}
	// The forward page honors the same caps.
	if err := r.SetLimits(2, MaxPageBytes); err != nil {
		t.Fatal(err)
	}
	after, err := r.After(context.Background(), encodeCursor("claude", testID, cursor{}))
	if err != nil || len(after.Turns) != 2 || !after.More {
		t.Fatalf("after cap: %d turns more=%v err=%v", len(after.Turns), after.More, err)
	}
}

func TestSetReadBudgetOnlyLowers(t *testing.T) {
	r, err := NewReader("claude", testID, &memSource{})
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []int64{0, MinReadBudget - 1, defaultReadBudget + 1} {
		if r.SetReadBudget(bad) == nil {
			t.Fatalf("budget %d accepted", bad)
		}
	}
	if err := r.SetReadBudget(2 << 20); err != nil || r.readBudget != 2<<20 {
		t.Fatalf("budget not set: %v", err)
	}
}
