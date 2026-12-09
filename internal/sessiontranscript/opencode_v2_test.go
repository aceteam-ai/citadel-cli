//go:build linux || darwin

package sessiontranscript

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestOpencodeV2TailReadsNewestTurnsAndSkipsWhatIsNotConversation(t *testing.T) {
	f := newOc2(t)
	f.turn(1, 1000, "user", "question one")
	// Rows that are not conversation. Their data is never read: it carries
	// sentinels that must not appear anywhere.
	f.msg("msg_00000002", 2, "system", 1001, `{"text":"SYSTEM-SENTINEL","time":{"created":1001}}`)
	f.msg("msg_00000003", 3, "model-switched", 1002, `{"model":{"id":"SWITCH-SENTINEL","providerID":"p"},"time":{"created":1002}}`)
	f.msg("msg_00000004", 4, "assistant", 1003, oc2Assistant(1003, true))
	f.part("msg_00000004", 0, `{"type":"reasoning","text":"REASONING-SENTINEL private chain of thought","native":{"NATIVE-SENTINEL":1}}`)
	f.part("msg_00000004", 1, oc2Text("answer one"))
	f.part("msg_00000004", 2, ocJSON(t, map[string]any{
		"type": "tool", "id": "call_1", "name": "bash", "native": map[string]any{"NATIVE-SENTINEL": 2},
		"state": map[string]any{
			"status": "completed", "input": map[string]any{"command": "ls -la"},
			"content":  []any{map[string]any{"type": "text", "text": "file-a file-b"}, map[string]any{"type": "file", "uri": "media:FILE-SENTINEL", "mime": "image/png"}},
			"metadata": map[string]any{"METADATA-SENTINEL": true},
		},
		"time": map[string]any{"created": 1},
	}))
	f.msg("msg_00000005", 5, "shell", 1004, `{"shellID":"s","command":"SHELL-SENTINEL","status":"completed","output":"SHELL-OUTPUT-SENTINEL"}`)
	f.msg("msg_00000006", 6, "synthetic", 1005, `{"text":"SYNTHETIC-SENTINEL"}`)
	f.msg("msg_00000007", 7, "skill", 1006, `{"text":"SKILL-SENTINEL"}`)
	f.msg("msg_00000008", 8, "compaction", 1007, `{"status":"completed","reason":"auto","summary":"COMPACTION-SENTINEL"}`)
	f.msg("msg_00000009", 9, "idle", 1008, `{"outcome":"succeeded","time":{"created":1008}}`)
	f.turn(10, 1009, "user", "question two")
	f.msg("msg_00000011", 11, "assistant", 1010, oc2Assistant(1010, true))
	f.part("msg_00000011", 0, ocJSON(t, map[string]any{
		"type": "tool", "id": "call_2", "name": "read",
		"state": map[string]any{"status": "error", "input": map[string]any{"path": "/etc/x"},
			"error": map[string]any{"type": "tool", "message": "boom happened", "response": map[string]any{"body": "RESPONSE-BODY-SENTINEL"}}},
	}))
	f.part("msg_00000011", 1, ocJSON(t, map[string]any{
		"type": "tool", "id": "call_3", "name": "glob",
		"state": map[string]any{"status": "streaming", "input": `{"pattern":"PARTIAL-INPUT-SENTINEL`},
	}))
	r := f.reader()
	page, err := r.Tail(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	if page.Degraded || page.Skipped != 0 || !page.StartReached || page.AdapterVersion != "opencode/2" || page.Harness != "opencode" {
		t.Fatalf("page %+v", page)
	}
	if got := fmt.Sprint(ids(page)); got != "[msg_00000001 msg_00000004 msg_00000010 msg_00000011]" {
		t.Fatalf("turns %s", got)
	}
	if page.Turns[0].Role != "user" || page.Turns[1].Role != "assistant" || page.Turns[0].Time == "" || page.Turns[1].Text != "answer one" {
		t.Fatalf("turn shape %+v", page.Turns)
	}
	idx, err := r.Summary(ctxBG)
	if err != nil || idx.Turns != 4 || !idx.TurnsExact || idx.Degraded || idx.AdapterVersion != "opencode/2" {
		t.Fatalf("summary %+v %v", idx, err)
	}
	raw, _ := json.Marshal([]any{page, idx})
	for _, want := range []string{"bash", "ls -la", "file-a file-b", "boom happened", "read", "glob"} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("%q missing from %s", want, raw)
		}
	}
	for _, bad := range []string{"SYSTEM-SENTINEL", "SWITCH-SENTINEL", "REASONING-SENTINEL", "chain of thought", "NATIVE-SENTINEL", "FILE-SENTINEL",
		"METADATA-SENTINEL", "SHELL-SENTINEL", "SHELL-OUTPUT-SENTINEL", "SYNTHETIC-SENTINEL", "SKILL-SENTINEL", "COMPACTION-SENTINEL",
		"RESPONSE-BODY-SENTINEL", "PARTIAL-INPUT-SENTINEL"} {
		if strings.Contains(string(raw), bad) {
			t.Fatalf("%q reached the output", bad)
		}
	}
}

// Reasoning is excluded twice: the part query never selects it, and a part
// whose JSON says reasoning is skipped whatever its type column says. A
// message that holds only reasoning is not a turn.
func TestOpencodeV2NeverReadsReasoning(t *testing.T) {
	f := newOc2(t)
	f.msg("msg_00000001", 1, "assistant", 1000, oc2Assistant(1000, true))
	f.part("msg_00000001", 0, `{"type":"reasoning","text":"ROW-REASONING-SENTINEL"}`)
	f.part("msg_00000001", 1, oc2Text("visible"))
	// A part whose type column lies.
	f.exec("INSERT INTO session_part (message_id, session_id, ordinal, type, call_id, time_created, time_updated, data) VALUES (?, ?, 2, 'text', NULL, 1, 1, ?)",
		"msg_00000001", ocSession, `{"type":"reasoning","text":"LYING-REASONING-SENTINEL"}`)
	f.msg("msg_00000002", 2, "assistant", 1001, oc2Assistant(1001, true))
	f.part("msg_00000002", 0, `{"type":"reasoning","text":"ONLY-REASONING-SENTINEL"}`)
	// Inline content from an older build.
	inline := `{"agent":"build","model":{"id":"m","providerID":"p"},"time":{"created":1002,"completed":1003},"content":[{"type":"reasoning","text":"INLINE-REASONING-SENTINEL"},{"type":"text","text":"inline text"}]}`
	f.msg("msg_00000003", 3, "assistant", 1002, inline)

	d := f.db()
	rows, err := d.db.QueryContext(ctxBG, partsQueryV2, int64(maxOpencodePartBytes), "msg_00000001", 10)
	if err != nil {
		t.Fatal(err)
	}
	var selected int
	for rows.Next() {
		var n int64
		var data *string
		if err := rows.Scan(&n, &data); err != nil {
			t.Fatal(err)
		}
		if data != nil && strings.Contains(*data, "ROW-REASONING-SENTINEL") {
			t.Fatal("the part query selected a reasoning part")
		}
		selected++
	}
	rows.Close()
	if selected != 2 {
		t.Fatalf("the part query selected %d rows, want the text part and the mislabelled one", selected)
	}

	r := f.reader()
	page, err := r.Tail(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(texts(page)); got != "[visible inline text]" {
		t.Fatalf("turns %s", got)
	}
	idx, _ := r.Summary(ctxBG)
	raw, _ := json.Marshal([]any{page, idx})
	for _, bad := range []string{"REASONING-SENTINEL"} {
		if strings.Contains(string(raw), bad) {
			t.Fatalf("%q reached the output", bad)
		}
	}
	if idx.Turns != 2 || page.Skipped != 0 {
		t.Fatalf("summary %+v skipped %d", idx, page.Skipped)
	}
}

func TestOpencodeV2RedactsPlantedSecrets(t *testing.T) {
	f := newOc2(t)
	secret := "ghp_" + strings.Repeat("aB3dE5gH7", 4)
	f.turn(1, 1000, "user", "my token is "+secret)
	f.msg("msg_00000002", 2, "assistant", 1001, oc2Assistant(1001, true))
	f.part("msg_00000002", 0, oc2Text("echo "+secret))
	f.part("msg_00000002", 1, ocJSON(t, map[string]any{"type": "tool", "id": "c", "name": "bash", "state": map[string]any{
		"status": "completed", "input": map[string]any{"command": "export GITHUB_TOKEN=" + secret, "api_key": "sk-ant-" + strings.Repeat("Zz9", 12)},
		"content": []any{map[string]any{"type": "text", "text": `{"token":"` + secret + `"}`}},
	}}))
	page, err := f.reader().Tail(ctxBG)
	if err != nil || len(page.Turns) != 2 {
		t.Fatalf("%v %+v", err, page)
	}
	raw, _ := json.Marshal(page)
	for _, bad := range []string{secret, "aB3dE5gH7aB3dE5gH7", "sk-ant-Zz9"} {
		if strings.Contains(string(raw), bad) {
			t.Fatalf("secret %q reached the output: %s", bad, raw)
		}
	}
}

// insertLoopV2 writes as opencode's projector does: a user message is one
// insert; an assistant message is inserted unfinished, gets its part rows, then
// is updated with its completion time and a new time_created (Step.Started
// rewrites it). Each step is its own commit. seq is the order; time_created
// runs backwards on purpose, because it is not the order.
func insertLoopV2(f *oc2, from int, stop <-chan struct{}, count *atomic.Int64) error {
	step := func(q string, args ...any) error {
		_, err := f.w.Exec(q, args...)
		return err
	}
	for ord := from; ; ord++ {
		select {
		case <-stop:
			return nil
		default:
		}
		id := oc2ID(ord)
		created := int64(9_000_000 - ord)
		if ord%2 == 0 {
			if err := step("INSERT INTO session_message (id, session_id, type, seq, time_created, time_updated, data) VALUES (?, ?, 'user', ?, ?, ?, ?)",
				id, ocSession, ord, created, created, oc2User(created, "new")); err != nil {
				return err
			}
		} else {
			if err := step("INSERT INTO session_message (id, session_id, type, seq, time_created, time_updated, data) VALUES (?, ?, 'assistant', ?, ?, ?, ?)",
				id, ocSession, ord, created, created, oc2Assistant(created, false)); err != nil {
				return err
			}
			time.Sleep(time.Millisecond)
			if err := step("INSERT INTO session_part (message_id, session_id, ordinal, type, call_id, time_created, time_updated, data) VALUES (?, ?, 0, 'text', NULL, 1, 1, ?)",
				id, ocSession, oc2Text("new")); err != nil {
				return err
			}
			time.Sleep(time.Millisecond)
			if err := step("UPDATE session_message SET data = ?, time_created = ? WHERE id = ?", oc2Assistant(created-5, true), created-5, id); err != nil {
				return err
			}
		}
		count.Add(1)
		time.Sleep(time.Millisecond)
	}
}

func TestOpencodeV2PagesWithoutDuplicatesWhileWriterInserts(t *testing.T) {
	f := newOc2(t)
	const initial = 230
	for i := 1; i <= initial; i++ {
		role := "user"
		if i%2 == 0 {
			role = "assistant"
		}
		// time_created is not the order here either: it repeats in threes.
		f.turn(i, int64(1000+i/3), role, fmt.Sprintf("m%d", i))
	}
	r := f.reader()

	stop := make(chan struct{})
	var inserted atomic.Int64
	var wg sync.WaitGroup
	var werr error
	wg.Add(1)
	go func() { defer wg.Done(); werr = insertLoopV2(f, 1000, stop, &inserted) }()
	waitFor(t, 5*time.Second, func() bool { return inserted.Load() >= 5 })

	first, err := r.Tail(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Turns) != 50 || first.Older == "" || first.StartReached || !strings.HasPrefix(first.Older, "o2.") {
		t.Fatalf("first page: %d turns, older=%q start=%v", len(first.Turns), first.Older, first.StartReached)
	}
	pages := []Page{first}
	for cur := first.Older; cur != ""; {
		mark := inserted.Load()
		waitFor(t, 5*time.Second, func() bool { return inserted.Load() >= mark+2 })
		p, err := r.Before(ctxBG, cur)
		if err != nil {
			t.Fatal(err)
		}
		pages = append(pages, p)
		cur = p.Older
		if len(pages) > 20 {
			t.Fatal("paging did not end")
		}
	}
	close(stop)
	wg.Wait()
	if werr != nil {
		t.Fatalf("writer: %v", werr)
	}
	if !pages[len(pages)-1].StartReached {
		t.Fatal("never reached the start")
	}

	var all []string
	for i := len(pages) - 1; i >= 0; i-- {
		all = append(all, ids(pages[i])...)
	}
	seen := map[string]bool{}
	prev := 0
	for _, id := range all {
		if seen[id] {
			t.Fatalf("%s returned twice", id)
		}
		seen[id] = true
		n := ordOf(t, id)
		if prev != 0 {
			want := prev + 1
			if prev == initial {
				want = 1000
			}
			if n != want {
				t.Fatalf("after %d came %d, want %d (skip or reorder)", prev, n, want)
			}
		}
		prev = n
	}
	if ordOf(t, all[0]) != 1 {
		t.Fatalf("run starts at %s", all[0])
	}

	// The forward cursor from the newest page picks up what was inserted since,
	// once and in order, including messages that were unfinished when the first
	// page was read.
	step := func(n int) int {
		if n == initial {
			return 1000
		}
		return n + 1
	}
	last := ordOf(t, ids(first)[len(first.Turns)-1])
	for cur := first.Newer; ; {
		p, err := r.After(ctxBG, cur)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range ids(p) {
			n := ordOf(t, id)
			if n != step(last) {
				t.Fatalf("forward: after %d came %d", last, n)
			}
			last = n
		}
		cur = p.Newer
		if !p.More {
			break
		}
	}
	if want := 999 + int(inserted.Load()); last != want {
		t.Fatalf("forward run ended at %d, want %d", last, want)
	}
}

// seq, not the message id or time_created, is the order. A fork copies rows
// with their parent's seq and ids that do not sort as text (msg_x_10 before
// msg_x_2), and a step rewrites time_created. Every page size, in both
// directions, must give the same run with no row twice: the keyset bound is
// strict, so no row is returned by the page that ends at it and the page that
// starts at it.
func TestOpencodeV2KeysetOrdersBySeqAcrossEveryPageBoundary(t *testing.T) {
	f := newOc2(t)
	const n = 23
	for i := 0; i < n; i++ {
		// seq starts at 0, as a fork's copied rows can. Ids sort in reverse,
		// and time_created runs against seq with ties.
		id := fmt.Sprintf("msg_fork_%d", n-i)
		f.msg(id, int64(i), "user", int64(5000-i/4), oc2User(1, fmt.Sprintf("s%d", i)))
	}
	want := make([]string, n)
	for i := range want {
		want[i] = fmt.Sprintf("s%d", i)
	}
	for limit := 1; limit <= 9; limit++ {
		r := f.reader()
		if err := r.SetLimits(limit, MaxPageBytes); err != nil {
			t.Fatal(err)
		}
		var back []string
		cur := ""
		for pages := 0; ; pages++ {
			if pages > n+2 {
				t.Fatalf("limit %d: no end", limit)
			}
			p, err := r.Before(ctxBG, cur)
			if err != nil {
				t.Fatal(err)
			}
			back = append(texts(p), back...)
			if p.Older == "" {
				break
			}
			cur = p.Older
		}
		if fmt.Sprint(back) != fmt.Sprint(want) {
			t.Fatalf("limit %d backward: %v", limit, back)
		}
		var fwd []string
		for cur := r.encodeCursor(r.db.startPos()); ; {
			p, err := r.After(ctxBG, cur)
			if err != nil {
				t.Fatal(err)
			}
			fwd = append(fwd, texts(p)...)
			cur = p.Newer
			if !p.More {
				break
			}
		}
		if fmt.Sprint(fwd) != fmt.Sprint(want) {
			t.Fatalf("limit %d forward: %v", limit, fwd)
		}
	}
}

func TestOpencodeV2CursorsAreBoundAndValidated(t *testing.T) {
	f := newOc2(t)
	for i := 1; i <= 6; i++ {
		f.turn(i, int64(1000+i), "user", fmt.Sprintf("m%d", i))
	}
	r := f.reader()
	r.SetLimits(2, MaxPageBytes)
	page, err := r.Tail(ctxBG)
	if err != nil || page.Older == "" || !strings.HasPrefix(page.Older, "o2.") {
		t.Fatalf("%v %+v", err, page)
	}
	bad := map[string]string{
		"garbage":       "nonsense",
		"file cursor":   "t1.5.l.deadbeef",
		"flipped check": page.Older[:len(page.Older)-1] + map[bool]string{true: "1", false: "0"}[page.Older[len(page.Older)-1] == '0'],
		"below start":   "o2.-2.~.00000000",
		"leading zero":  "o2.04.~.00000000",
		"row id":        "o2.4.msg_00000004.00000000",
		"empty":         "o2...",
		"extra part":    page.Older + ".x",
		// A 1.x cursor, and the same position forged in the 2.x form.
		"1.x cursor":         encodeRowCursor("opencode", ocSession, ocPos{t: 4}),
		"1.x check, 2.x tag": "o2.4.~." + rowCursorCheckFor(ocLayoutV1, "opencode", ocSession, ocPos{t: 4}),
		"other session":      encodeRowCursorFor(ocLayoutV2, "opencode", ocOtherSession, ocPos{t: 4}),
	}
	for name, cur := range bad {
		if _, err := r.Before(ctxBG, cur); !errors.Is(err, ErrCursor) {
			t.Fatalf("%s: before: %v", name, err)
		}
		if _, err := r.After(ctxBG, cur); !errors.Is(err, ErrCursor) {
			t.Fatalf("%s: after: %v", name, err)
		}
	}
	// A well formed cursor past the end is just empty.
	far := encodeRowCursorFor(ocLayoutV2, "opencode", ocSession, ocPos{t: 9_999_999_999_999})
	p, err := r.After(ctxBG, far)
	if err != nil || len(p.Turns) != 0 || p.Newer != far {
		t.Fatalf("%v %+v", err, p)
	}
	// A 2.x cursor is refused by a 1.x session.
	g := newOcFix(t)
	g.turn(1, 1000, "user", "x")
	if _, err := g.reader().After(ctxBG, page.Older); !errors.Is(err, ErrCursor) {
		t.Fatalf("2.x cursor on a 1.x session: %v", err)
	}
}

func TestOpencodeV2HoldsAnUnfinishedAssistantMessage(t *testing.T) {
	f := newOc2(t)
	f.turn(1, 1000, "user", "question")
	f.msg("msg_00000002", 2, "assistant", 1001, oc2Assistant(1001, false))
	r := f.reader()
	// No parts yet: held.
	page, err := r.Tail(ctxBG)
	if err != nil || fmt.Sprint(texts(page)) != "[question]" {
		t.Fatalf("%v %v", err, texts(page))
	}
	f.part("msg_00000002", 0, oc2Text("partial answer"))
	// Parts, still unfinished, and rows that settle nothing follow it: a shell
	// run and a notice. It is still held, and the cursors stay before it.
	f.msg("msg_00000003", 3, "shell", 1002, `{"shellID":"s","command":"ls","status":"running"}`)
	f.msg("msg_00000004", 4, "system", 1003, `{"text":"notice"}`)
	page, err = r.Tail(ctxBG)
	if err != nil || fmt.Sprint(texts(page)) != "[question]" {
		t.Fatalf("unfinished message returned: %v %v", err, texts(page))
	}
	p, err := r.After(ctxBG, page.Newer)
	if err != nil || len(p.Turns) != 0 {
		t.Fatalf("%v %+v", err, p)
	}
	cur := p.Newer
	again, err := r.After(ctxBG, cur)
	if err != nil || len(again.Turns) != 0 {
		t.Fatalf("%v %+v", err, again)
	}
	// It completes: returned once, then not again.
	f.exec("UPDATE session_message SET data = ? WHERE id = 'msg_00000002'", oc2Assistant(1001, true))
	got, err := r.After(ctxBG, again.Newer)
	if err != nil || fmt.Sprint(texts(got)) != "[partial answer]" {
		t.Fatalf("%v %v", err, texts(got))
	}
	rest, err := r.After(ctxBG, got.Newer)
	if err != nil || len(rest.Turns) != 0 {
		t.Fatalf("repeat: %v %v", err, texts(rest))
	}

	// A user message after an unfinished assistant message settles it (a new
	// step marks the previous one completed): a crashed step never hides what
	// follows, in either direction.
	f.msg("msg_00000005", 5, "assistant", 1004, oc2Assistant(1004, false))
	f.part("msg_00000005", 0, oc2Text("abandoned"))
	held, err := r.After(ctxBG, rest.Newer)
	if err != nil || len(held.Turns) != 0 {
		t.Fatalf("%v %v", err, texts(held))
	}
	f.turn(6, 1005, "user", "next question")
	next, err := r.After(ctxBG, held.Newer)
	if err != nil || fmt.Sprint(texts(next)) != "[abandoned next question]" {
		t.Fatalf("%v %v", err, texts(next))
	}
	tail, err := r.Tail(ctxBG)
	if err != nil || fmt.Sprint(texts(tail)) != "[question partial answer abandoned next question]" {
		t.Fatalf("%v %v", err, texts(tail))
	}

	// The idle marker settles it, and so does an error.
	f.msg("msg_00000007", 7, "assistant", 1006, oc2Assistant(1006, false))
	f.part("msg_00000007", 0, oc2Text("interrupted"))
	if p, err := r.After(ctxBG, next.Newer); err != nil || len(p.Turns) != 0 {
		t.Fatalf("%v %v", err, texts(p))
	}
	f.msg("msg_00000008", 8, "idle", 1007, `{"outcome":"interrupted"}`)
	if p, err := r.After(ctxBG, next.Newer); err != nil || fmt.Sprint(texts(p)) != "[interrupted]" {
		t.Fatalf("idle: %v %v", err, texts(p))
	}
	f.msg("msg_00000009", 9, "assistant", 1008, `{"agent":"build","model":{"id":"m","providerID":"p"},"content":[],"time":{"created":1008},"error":{"type":"x","message":"failed"}}`)
	f.part("msg_00000009", 0, oc2Text("failed step"))
	if p, err := r.After(ctxBG, next.Newer); err != nil || !strings.Contains(fmt.Sprint(texts(p)), "failed step") {
		t.Fatalf("error: %v %v", err, texts(p))
	}
}

func TestOpencodeV2ReadsInlineAndPartRowContentInOrder(t *testing.T) {
	f := newOc2(t)
	// A row an older build wrote inline after its parts were split reads as
	// the part rows followed by the inline content.
	inline := `{"agent":"build","model":{"id":"m","providerID":"p"},"time":{"created":1000,"completed":1001},"content":[{"type":"text","text":"inline second"}]}`
	f.msg("msg_00000001", 1, "assistant", 1000, inline)
	f.part("msg_00000001", 0, oc2Text("row first"))
	// A legacy row never split keeps everything inline.
	legacy := `{"agent":"build","model":{"id":"m","providerID":"p"},"time":{"created":1002,"completed":1003},"content":[{"type":"text","text":"only inline"}]}`
	f.msg("msg_00000002", 2, "assistant", 1002, legacy)
	page, err := f.reader().Tail(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	if got := texts(page); len(got) != 2 || got[0] != "row first\ninline second" || got[1] != "only inline" {
		t.Fatalf("turns %q", got)
	}
}

func TestOpencodeV2MalformedRowsAreSkippedNotFatal(t *testing.T) {
	f := newOc2(t)
	f.turn(1, 1000, "user", "before")
	f.msg("msg_00000002", 2, "user", 1001, `{not json`)
	f.turn(3, 1002, "assistant", "after")
	f.msg("msg_00000004", 4, "assistant", 1003, oc2Assistant(1003, true))
	f.exec("INSERT INTO session_part (message_id, session_id, ordinal, type, call_id, time_created, time_updated, data) VALUES ('msg_00000004', ?, 0, 'text', NULL, 1, 1, '[1,2')", ocSession)
	f.turn(5, 1004, "user", "last")
	page, err := f.reader().Tail(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(texts(page)); got != "[before after last]" {
		t.Fatalf("turns %s", got)
	}
	if !page.Degraded || page.DegradedReason != ReasonShape || page.Skipped != 2 {
		t.Fatalf("page %+v", page)
	}
}

func TestOpencodeV2OversizeRowsAreCountedNotLoaded(t *testing.T) {
	f := newOc2(t)
	f.turn(1, 1000, "user", "small")
	// A user message over its cap, an assistant part over its cap, and rows of
	// ignored types that are over every cap and must not count at all.
	f.msg("msg_00000002", 2, "user", 1001, `{"text":"never seen","pad":"`+strings.Repeat("x", maxOpencodeV2MessageBytes)+`"}`)
	f.msg("msg_00000003", 3, "assistant", 1002, oc2Assistant(1002, true))
	f.part("msg_00000003", 0, `{"type":"text","text":"`+strings.Repeat("y", maxOpencodePartBytes)+`"}`)
	f.part("msg_00000003", 1, oc2Text("small part"))
	f.msg("msg_00000004", 4, "shell", 1003, `{"output":"`+strings.Repeat("z", maxOpencodeV2MessageBytes+10)+`"}`)
	f.msg("msg_00000005", 5, "compaction", 1004, `{"summary":"`+strings.Repeat("c", maxOpencodeV2MessageBytes+10)+`"}`)
	page, err := f.reader().Tail(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(texts(page)); got != "[small small part]" {
		t.Fatalf("turns %q", got)
	}
	if page.Skipped != 2 {
		t.Fatalf("skipped %d, want the message and the part only", page.Skipped)
	}

	// The size is answered by SQLite from the stored length, in bytes: the
	// ignored rows' data is not selected, and multi byte text over the cap by
	// bytes is over it.
	d := f.db()
	tx, err := d.db.BeginTx(ctxBG, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	rows, err := d.messagesV2(ctxBG, tx, ocSession, false, nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		switch row.kind {
		case "shell", "compaction":
			if row.data != nil || row.size < maxOpencodeV2MessageBytes {
				t.Fatalf("ignored row %s: %d bytes, data loaded=%v", row.id, row.size, row.data != nil)
			}
		case "user":
			if row.id == "msg_00000002" && (row.data != nil || row.size < maxOpencodeV2MessageBytes) {
				t.Fatalf("oversize user row loaded: %d", row.size)
			}
		}
	}
	g := newOc2(t)
	g.msg("msg_00000001", 1, "assistant", 1000, oc2Assistant(1000, true))
	g.part("msg_00000001", 0, `{"type":"text","text":"`+strings.Repeat("é", 5<<19)+`"}`)
	g.part("msg_00000001", 1, oc2Text("kept"))
	dd := g.db()
	prow, err := dd.db.QueryContext(ctxBG, partsQueryV2, int64(maxOpencodePartBytes), "msg_00000001", 10)
	if err != nil {
		t.Fatal(err)
	}
	defer prow.Close()
	var got []struct {
		n     int64
		valid bool
	}
	for prow.Next() {
		var n int64
		var data *string
		if err := prow.Scan(&n, &data); err != nil {
			t.Fatal(err)
		}
		got = append(got, struct {
			n     int64
			valid bool
		}{n, data != nil})
	}
	if len(got) != 2 || got[0].n < 5<<20 || got[0].valid || !got[1].valid {
		t.Fatalf("size check: %+v", got)
	}
}

func TestOpencodeV2PartCountIsBounded(t *testing.T) {
	f := newOc2(t)
	f.msg("msg_00000001", 1, "assistant", 1000, oc2Assistant(1000, true))
	for i := 0; i < maxOpencodeParts+40; i++ {
		f.part("msg_00000001", i, fmt.Sprintf(`{"type":"text","text":"p%d"}`, i))
	}
	page, err := f.reader().Tail(ctxBG)
	if err != nil || len(page.Turns) != 1 {
		t.Fatalf("%v %+v", err, page)
	}
	if page.Skipped != 1 || strings.Contains(page.Turns[0].Text, fmt.Sprintf("p%d", maxOpencodeParts+10)) {
		t.Fatalf("skipped %d, text %d bytes", page.Skipped, len(page.Turns[0].Text))
	}
}

func TestOpencodeV2StopsAtBudgetsAndSaysSo(t *testing.T) {
	f := newOc2(t)
	for i := 1; i <= 40; i++ {
		f.turn(i, int64(1000+i), "user", strings.Repeat("z", 1000))
	}
	r := f.reader()
	r.readBudget = 5000
	page, err := r.Tail(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	if !page.Bounded || len(page.Turns) == 0 || len(page.Turns) >= 40 || page.Older == "" {
		t.Fatalf("page: %d turns bounded=%v older=%q", len(page.Turns), page.Bounded, page.Older)
	}
	r.readBudget = defaultReadBudget
	rest, err := r.Before(ctxBG, page.Older)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, id := range append(ids(page), ids(rest)...) {
		if seen[id] {
			t.Fatalf("%s twice", id)
		}
		seen[id] = true
	}
	if len(seen) != 40 {
		t.Fatalf("%d turns across both pages", len(seen))
	}
	// The scan cap bounds a session of rows that yield no turn.
	g := newOc2(t)
	g.exec("WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?) INSERT INTO session_message (id, session_id, type, seq, time_created, time_updated, data) SELECT printf('msg_%08d', i), ?, 'system', i, 1000 + i, 1, '{}' FROM n",
		maxOpencodeScan+500, ocSession)
	gp, err := g.reader().Tail(ctxBG)
	if err != nil || !gp.Bounded || len(gp.Turns) != 0 || gp.Older == "" {
		t.Fatalf("scan cap: %v %+v", err, gp)
	}
}

func TestOpencodeV2Summary(t *testing.T) {
	f := newOc2(t)
	for i := 1; i <= 7; i++ {
		f.turn(i, int64(1000+i), "user", fmt.Sprintf("message %d with ghp_%s", i, strings.Repeat("aB3dE5gH7", 4)))
	}
	f.msg("msg_00000008", 8, "idle", 1100, `{"outcome":"succeeded"}`)
	idx, err := f.reader().Summary(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	if idx.Turns != 7 || !idx.TurnsExact || idx.AdapterVersion != "opencode/2" || idx.LastTurnAt == "" || idx.Bytes <= 0 || idx.Degraded {
		t.Fatalf("summary %+v", idx)
	}
	if !strings.HasPrefix(idx.Digest, "message 7") || strings.Contains(idx.Digest, "aB3dE5gH7") {
		t.Fatalf("digest %q", idx.Digest)
	}
	g := newOc2(t)
	g.exec("WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?) INSERT INTO session_message (id, session_id, type, seq, time_created, time_updated, data) SELECT printf('msg_%08d', i), ?, 'user', i, 1000 + i, 1, ? FROM n",
		maxSummaryRows+100, ocSession, oc2User(1, "x"))
	big, err := g.reader().Summary(ctxBG)
	if err != nil || big.TurnsExact || big.Turns != maxSummaryRows {
		t.Fatalf("%v %+v", err, big)
	}
}

// bigMessageV2 inserts an assistant message whose parts are each under the
// part cap but together over a small read budget.
func bigMessageV2(f *oc2, ord, parts, partBytes int) {
	id := oc2ID(ord)
	f.msg(id, int64(ord), "assistant", int64(1000*ord), oc2Assistant(int64(1000*ord), true))
	for i := 0; i < parts; i++ {
		f.part(id, i, `{"type":"text","text":"`+strings.Repeat("b", partBytes)+`"}`)
	}
}

func overBudgetV2(t *testing.T, budget int64) *Reader {
	f := newOc2(t)
	f.turn(1, 1000, "user", "first")
	bigMessageV2(f, 2, 3, 3<<20)
	f.turn(3, 3000, "user", "third")
	f.turn(4, 4000, "user", "fourth")
	r := f.reader()
	if err := r.SetReadBudget(budget); err != nil {
		t.Fatal(err)
	}
	return r
}

// A message larger than the whole read budget must not stop paging: the first
// row of a walk is always returned, so a cursor always advances.
func TestOpencodeV2PagesPastAMessageOverTheBudget(t *testing.T) {
	for name, budget := range overBudgets {
		t.Run(name+" backward", func(t *testing.T) {
			r := overBudgetV2(t, budget)
			tail, err := r.Tail(ctxBG)
			if err != nil || fmt.Sprint(texts(tail)) != "[third fourth]" || tail.Older == "" || !tail.Bounded {
				t.Fatalf("tail: %v %+v", err, tail)
			}
			var got []string
			cur := tail.Older
			for i := 0; cur != ""; i++ {
				if i > 5 {
					t.Fatal("Before did not terminate")
				}
				p, err := r.Before(ctxBG, cur)
				if err != nil {
					t.Fatal(err)
				}
				if p.Older == cur {
					t.Fatalf("cursor did not move: %q", cur)
				}
				if len(p.Turns) == 0 && p.Older == "" && !p.StartReached {
					t.Fatalf("Before stopped short of the start: %+v", p)
				}
				if i == 0 && !(p.Bounded && p.Truncated) {
					t.Fatalf("first page not marked: %+v", p)
				}
				got = append(ids(p), got...)
				cur = p.Older
			}
			if !strings.Contains(strings.Join(got, ","), "msg_00000001") {
				t.Fatalf("never reached the oldest message: %v", got)
			}
		})
		t.Run(name+" forward", func(t *testing.T) {
			r := overBudgetV2(t, budget)
			cur := encodeRowCursorFor(ocLayoutV2, "opencode", ocSession, ocPos{t: 1})
			var fwd []string
			for i := 0; ; i++ {
				if i > 6 {
					t.Fatal("After did not terminate")
				}
				p, err := r.After(ctxBG, cur)
				if err != nil {
					t.Fatal(err)
				}
				if p.Newer == cur && p.More {
					t.Fatalf("After made no progress and asked to be called again: %+v", p)
				}
				if i == 0 && !(p.Bounded && p.Truncated) {
					t.Fatalf("first page not marked: %+v", p)
				}
				fwd = append(fwd, ids(p)...)
				cur = p.Newer
				if !p.More {
					break
				}
			}
			joined := strings.Join(fwd, ",")
			if !strings.HasSuffix(joined, "msg_00000004") || !strings.Contains(joined, "msg_00000003") {
				t.Fatalf("follower stopped at %v", fwd)
			}
		})
	}
}
