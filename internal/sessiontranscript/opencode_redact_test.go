//go:build linux || darwin

package sessiontranscript

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func ocJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestOpencodeExcludesReasoningAndHarnessInjectedText(t *testing.T) {
	f := newOcFix(t)
	f.message("msg_00000001", 1000, ocMsgJSON("user", true))
	f.part("msg_00000001", "prt_00000001_0", `{"type":"text","text":"real question"}`)
	f.part("msg_00000001", "prt_00000001_1", `{"type":"text","text":"SYNTHETIC-SENTINEL","synthetic":true}`)
	f.part("msg_00000001", "prt_00000001_2", `{"type":"text","text":"IGNORED-SENTINEL","ignored":true}`)
	f.part("msg_00000001", "prt_00000001_3", `{"type":"file","mime":"text/plain","filename":"FILE-SENTINEL.txt","url":"file:///x"}`)
	f.message("msg_00000002", 1001, ocMsgJSON("assistant", true))
	f.part("msg_00000002", "prt_00000002_0", `{"type":"step-start"}`)
	f.part("msg_00000002", "prt_00000002_1", `{"type":"reasoning","text":"REASONING-SENTINEL private chain of thought","time":{"start":1,"end":2}}`)
	f.part("msg_00000002", "prt_00000002_2", `{"type":"text","text":"the answer"}`)
	f.part("msg_00000002", "prt_00000002_3", `{"type":"step-finish","reason":"stop","cost":0,"tokens":{"input":1,"output":1,"reasoning":1,"cache":{"read":0,"write":0}}}`)
	f.part("msg_00000002", "prt_00000002_4", `{"type":"patch","hash":"PATCH-SENTINEL","files":["a"]}`)
	// A message that holds only reasoning is not a turn.
	f.message("msg_00000003", 1002, ocMsgJSON("assistant", true))
	f.part("msg_00000003", "prt_00000003_0", `{"type":"reasoning","text":"ONLY-REASONING-SENTINEL","time":{"start":1,"end":2}}`)
	r := f.reader()
	page, err := r.Tail(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(texts(page)); got != "[real question the answer]" {
		t.Fatalf("turns %s", got)
	}
	idx, _ := r.Summary(ctxBG)
	raw, _ := json.Marshal([]any{page, idx})
	for _, bad := range []string{"REASONING-SENTINEL", "SYNTHETIC-SENTINEL", "IGNORED-SENTINEL", "FILE-SENTINEL", "PATCH-SENTINEL", "chain of thought"} {
		if strings.Contains(string(raw), bad) {
			t.Fatalf("%q reached the output", bad)
		}
	}
	if idx.Turns != 2 {
		t.Fatalf("summary counted %d turns", idx.Turns)
	}
}

func TestOpencodeToolPartsBecomeCallsAndResults(t *testing.T) {
	f := newOcFix(t)
	f.message("msg_00000001", 1000, ocMsgJSON("assistant", true))
	f.part("msg_00000001", "prt_00000001_0", ocJSON(t, map[string]any{"type": "tool", "callID": "c1", "tool": "bash", "state": map[string]any{
		"status": "completed", "input": map[string]any{"command": "ls"}, "output": "file-a\nfile-b", "title": "ls", "metadata": map[string]any{}, "time": map[string]any{"start": 1, "end": 2}}}))
	f.part("msg_00000001", "prt_00000001_1", ocJSON(t, map[string]any{"type": "tool", "callID": "c2", "tool": "read", "state": map[string]any{
		"status": "error", "input": map[string]any{"filePath": "/x"}, "error": "no such file", "time": map[string]any{"start": 1, "end": 2}}}))
	f.part("msg_00000001", "prt_00000001_2", ocJSON(t, map[string]any{"type": "tool", "callID": "c3", "tool": "edit", "state": map[string]any{
		"status": "running", "input": map[string]any{"filePath": "/y"}, "time": map[string]any{"start": 1}}}))
	page, err := f.reader().Tail(ctxBG)
	if err != nil || len(page.Turns) != 1 {
		t.Fatalf("%v %+v", err, page)
	}
	s := page.Turns[0].ToolSummary
	for _, want := range []string{"call: bash", "ls", "file-a", "call: read", "no such file", "call: edit"} {
		if !strings.Contains(s, want) {
			t.Fatalf("tool summary lacks %q: %s", want, s)
		}
	}
	if strings.Count(s, "result (") != 2 {
		t.Fatalf("a running tool has no result: %s", s)
	}
}

func TestOpencodeRedactsPlantedSecrets(t *testing.T) {
	secrets := []string{
		"ghp_" + strings.Repeat("aB3dE5gH7", 4),
		"AKIA" + strings.Repeat("Z", 16),
		"Authorization: Bearer zzzzzzzzzzzzzzzzzzzzzzzzzz",
		`{"password": "planted-hunter2-value"}`,
		"postgres://admin:planted-urlpw@db.example/app",
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJwbGFudGVkIn0.planted-sig-value",
		"-----BEGIN RSA PRIVATE KEY-----\nplanted-pem-body\n-----END RSA PRIVATE KEY-----",
	}
	frags := []string{"aB3dE5gH7", "AKIAZZ", "zzzzzzzzzzzz", "planted-hunter2", "planted-urlpw", "planted-sig", "planted-pem-body"}
	f := newOcFix(t)
	ord := 0
	for _, s := range secrets {
		ord++
		f.turn(ord, int64(1000+ord), "assistant", "before "+s+" after")
		ord++
		f.turn(ord, int64(1000+ord), "user", "user typed "+s)
	}
	// A secret that straddles the 32 KB cut must not survive as a fragment.
	ord++
	f.turn(ord, int64(1000+ord), "assistant", strings.Repeat("a", MaxTurnTextBytes-len(TruncationMarker)-10)+secrets[0]+" tail")
	// Tool input, output and error text.
	ord++
	id := fmt.Sprintf("msg_%08d", ord)
	f.message(id, int64(1000+ord), ocMsgJSON("assistant", true))
	f.part(id, id+"_0", ocJSON(t, map[string]any{"type": "tool", "callID": "c", "tool": "bash", "state": map[string]any{
		"status": "completed", "input": map[string]any{"command": "curl -H '" + secrets[2] + "'", "password": "planted-pw-789", "nested": []any{map[string]any{"api_token": "planted-pw-000"}}},
		"output": ocJSON(t, map[string]any{"output": "out " + secrets[1], "auth": "planted-key-zzz", "password": "planted-pw-111"}), "title": "t", "metadata": map[string]any{}, "time": map[string]any{"start": 1, "end": 2}}}))
	f.part(id, id+"_1", ocJSON(t, map[string]any{"type": "tool", "callID": "d", "tool": "bash", "state": map[string]any{
		"status": "error", "input": map[string]any{"command": `export DB_PASSWORD="planted-pw-123"`}, "error": `curl -d '{"password":"planted-pw-456"}' https://x.example`,
		"time": map[string]any{"start": 1, "end": 2}}}))

	r := f.reader()
	var all []Page
	cur := ""
	for {
		p, err := r.Before(ctxBG, cur)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, p)
		if p.Older == "" {
			break
		}
		cur = p.Older
	}
	idx, err := r.Summary(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal([]any{all, idx})
	for _, frag := range append(frags, "planted-pw-789", "planted-pw-000", "planted-pw-111", "planted-key-zzz", "planted-pw-123", "planted-pw-456") {
		if strings.Contains(string(raw), frag) {
			t.Fatalf("secret fragment %q leaked", frag)
		}
	}
	if strings.Contains(string(raw), "ghp_aB3") || !strings.Contains(string(raw), "[redacted]") {
		t.Fatal("straddling secret leaked a prefix, or nothing was marked")
	}
}

func TestOpencodeRedactsBeforeClipping(t *testing.T) {
	secret := "ghp_" + strings.Repeat("aB3dE5gH7", 4)
	call := strings.Repeat("c", maxToolCallBytes-len(TruncationMarker)-10) + secret
	head := strings.Repeat("h", ToolEdgeBytes-10) + secret + strings.Repeat("m", 20000)
	tail := secret + strings.Repeat("y", ToolEdgeBytes-30)
	f := newOcFix(t)
	f.message("msg_00000001", 1000, ocMsgJSON("assistant", true))
	f.part("msg_00000001", "prt_1", ocJSON(t, map[string]any{"type": "tool", "callID": "c", "tool": "bash", "state": map[string]any{
		"status": "completed", "input": call, "output": head + tail, "title": "t", "metadata": map[string]any{}, "time": map[string]any{"start": 1, "end": 2}}}))
	f.part("msg_00000001", "prt_2", ocJSON(t, map[string]any{"type": "text", "text": strings.Repeat("a", MaxTurnTextBytes-len(TruncationMarker)-10) + secret + strings.Repeat("z", 20000)}))
	page, err := f.reader().Tail(ctxBG)
	if err != nil || len(page.Turns) != 1 {
		t.Fatalf("%v %+v", err, page)
	}
	joined := page.Turns[0].Text + page.Turns[0].ToolSummary
	for _, bad := range []string{"ghp_", "aB3dE5gH7aB3", "E5gH7aB3dE5"} {
		if strings.Contains(joined, bad) {
			t.Fatalf("fragment %q survived a clip", bad)
		}
	}
	if strings.Count(joined, "[redacted]") < 3 || !page.Truncated {
		t.Fatalf("expected each straddling secret replaced whole: %d", strings.Count(joined, "[redacted]"))
	}
}

func TestOpencodePageAndTurnBoundsHold(t *testing.T) {
	f := newOcFix(t)
	for i := 1; i <= 60; i++ {
		f.turn(i, int64(1000+i), "user", strings.Repeat("w", MaxTurnTextBytes*2))
	}
	r := f.reader()
	page, err := r.Tail(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(page)
	if len(raw) > MaxPageBytes || len(page.Turns) > MaxPageTurns || !page.Truncated || page.Older == "" {
		t.Fatalf("page %d bytes %d turns truncated=%v older=%q", len(raw), len(page.Turns), page.Truncated, page.Older)
	}
	for _, tn := range page.Turns {
		if len(tn.Text) > MaxTurnTextBytes || !strings.HasSuffix(tn.Text, TruncationMarker) {
			t.Fatalf("turn text %d bytes", len(tn.Text))
		}
	}
	if err := r.SetLimits(3, MinPageBytes); err != nil {
		t.Fatal(err)
	}
	small, err := r.Tail(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	rawSmall, _ := json.Marshal(small)
	if len(rawSmall) > MinPageBytes || len(small.Turns) < 1 {
		t.Fatalf("small page %d bytes %d turns", len(rawSmall), len(small.Turns))
	}
	if r.SetLimits(MaxPageTurns+1, MaxPageBytes) == nil || r.SetLimits(1, MaxPageBytes+1) == nil || r.SetReadBudget(defaultReadBudget+1) == nil {
		t.Fatal("a cap was raised")
	}
}
