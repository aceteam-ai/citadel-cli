package localaudit

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func fixedClock(t time.Time) func() time.Time { return func() time.Time { return t } }

func writeN(t *testing.T, l *Log, n int, session string) {
	t.Helper()
	for i := 0; i < n; i++ {
		if _, err := l.Append(Record{SessionID: session, Actor: "agent", IntendedAction: "click", Class: "W", ResultingAction: "ok"}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestChainVerifiesAndResumesAcrossOpen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "audit")
	now := time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC)
	l, err := Open(dir, 0, fixedClock(now))
	if err != nil {
		t.Fatal(err)
	}
	writeN(t, l, 3, "cb-1")
	// A month boundary and a reopen must continue the same chain.
	l2, err := Open(dir, 0, fixedClock(now.Add(2*time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	writeN(t, l2, 2, "cb-2")
	res, err := Verify(dir)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if res.Records != 5 || res.FirstSeq != 1 || res.LastSeq != 5 || res.Truncated {
		t.Fatalf("verify result: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(dir, "2026-12.jsonl")); err != nil {
		t.Fatal("records should roll into the new month's file")
	}
	recs, _ := Read(dir, Filter{SessionID: "cb-2"})
	if len(recs) != 2 || recs[0].Source != "local" {
		t.Fatalf("read filter: %+v", recs)
	}
	if recs, _ := Read(dir, Filter{Limit: 2}); len(recs) != 2 || recs[1].Seq != 5 {
		t.Fatalf("read limit: %+v", recs)
	}
}

func TestVerifyDetectsEditRemovalAndReorder(t *testing.T) {
	mk := func(t *testing.T) (string, string) {
		dir := filepath.Join(t.TempDir(), "audit")
		l, err := Open(dir, 0, fixedClock(time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)))
		if err != nil {
			t.Fatal(err)
		}
		writeN(t, l, 4, "cb-1")
		return dir, filepath.Join(dir, "2026-11.jsonl")
	}
	lines := func(p string) []string {
		b, _ := os.ReadFile(p)
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	put := func(p string, ls []string) { _ = os.WriteFile(p, []byte(strings.Join(ls, "\n")+"\n"), 0o600) }

	t.Run("edited", func(t *testing.T) {
		dir, p := mk(t)
		ls := lines(p)
		ls[1] = strings.Replace(ls[1], `"resulting_action":"ok"`, `"resulting_action":"refused"`, 1)
		put(p, ls)
		if _, err := Verify(dir); err == nil || !strings.Contains(err.Error(), "modified") {
			t.Fatalf("want modified, got %v", err)
		}
	})
	t.Run("removed", func(t *testing.T) {
		dir, p := mk(t)
		ls := lines(p)
		put(p, append(ls[:1], ls[2:]...))
		if _, err := Verify(dir); err == nil || !strings.Contains(err.Error(), "chain broken") {
			t.Fatalf("want chain broken, got %v", err)
		}
	})
	t.Run("reordered", func(t *testing.T) {
		dir, p := mk(t)
		ls := lines(p)
		ls[1], ls[2] = ls[2], ls[1]
		put(p, ls)
		if _, err := Verify(dir); err == nil {
			t.Fatal("reorder must be detected")
		}
	})

}

func TestRetentionRemovesOldMonths(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "audit")
	old, err := Open(dir, 0, fixedClock(time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC)))
	if err != nil {
		t.Fatal(err)
	}
	writeN(t, old, 1, "cb-old")
	recent, err := Open(dir, 0, fixedClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)))
	if err != nil {
		t.Fatal(err)
	}
	writeN(t, recent, 1, "cb-new")
	if _, err := Open(dir, 0, fixedClock(time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC))); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "2026-06.jsonl")); !os.IsNotExist(err) {
		t.Fatal("a month older than 90 days should be removed")
	}
	if _, err := os.Stat(filepath.Join(dir, "2026-10.jsonl")); err != nil {
		t.Fatal("a recent month must be kept")
	}
	res, err := Verify(dir)
	if err != nil || !res.Truncated || res.FirstSeq != 2 {
		t.Fatalf("verify after retention: %+v %v", res, err)
	}
	a, _ := readAnchor(dir)
	if a.PrunedSeq != 1 {
		t.Fatalf("retention must record what it removed: %+v", a)
	}
}

func TestRedactURLAndErrors(t *testing.T) {
	for in, want := range map[string][2]string{
		"https://user:pw@shop.test/reset/TOKEN123?token=abc#frag": {"https://shop.test", "nonempty"},
		"http://a.test/":             {"http://a.test", ""},
		"about:blank":                {"about:blank", ""},
		"data:text/plain,SECRET":     {"data:", ""},
		"javascript:alert('SECRET')": {"javascript:", ""},
		"":                           {"", ""},
	} {
		o, h := RedactURL(in)
		if o != want[0] || (want[1] == "" && h != "") || (want[1] == "nonempty" && len(h) != 16) {
			t.Errorf("%q: got %q %q", in, o, h)
		}
	}
	msg := SanitizeError(`navigation refused: http://shop.test/reset/TOKEN123?x=SECRET and data:text/plain,SECRET`)
	if strings.Contains(msg, "TOKEN123") || strings.Contains(msg, "SECRET") || !strings.Contains(msg, "navigation refused") {
		t.Fatalf("error not sanitized: %s", msg)
	}
}

func TestTornTailIsQuarantinedOnOpen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "audit")
	clock := fixedClock(time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC))
	l, err := Open(dir, 0, clock)
	if err != nil {
		t.Fatal(err)
	}
	writeN(t, l, 2, "cb-1")
	p := filepath.Join(dir, "2026-11.jsonl")
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o600)
	_, _ = f.WriteString(`{"v":1,"seq":3,"created_at":"2026-11-0`)
	f.Close()
	l2, err := Open(dir, 0, clock)
	if err != nil {
		t.Fatalf("a torn final line must not wedge the log: %v", err)
	}
	writeN(t, l2, 1, "cb-1")
	res, err := Verify(dir)
	if err != nil || res.Records != 4 {
		t.Fatalf("verify after repair: %+v %v", res, err)
	}
	if side, _ := filepath.Glob(p + ".torn-*"); len(side) != 1 {
		t.Fatal("the torn line should be kept in a side file")
	}
	recs, _ := Read(dir, Filter{})
	if recs[2].IntendedAction != "repair" {
		t.Fatalf("the repair should be recorded: %+v", recs[2])
	}
}

func TestVerifyDetectsMissingTailAndUnretainedHead(t *testing.T) {
	mk := func(t *testing.T) (string, string) {
		dir := filepath.Join(t.TempDir(), "audit")
		l, err := Open(dir, 0, fixedClock(time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)))
		if err != nil {
			t.Fatal(err)
		}
		writeN(t, l, 4, "cb-1")
		return dir, filepath.Join(dir, "2026-11.jsonl")
	}
	lines := func(p string) []string {
		b, _ := os.ReadFile(p)
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	put := func(p string, ls []string) { _ = os.WriteFile(p, []byte(strings.Join(ls, "\n")+"\n"), 0o600) }

	dir, p := mk(t)
	put(p, lines(p)[:2])
	if _, err := Verify(dir); err == nil || !strings.Contains(err.Error(), "removed from the end") {
		t.Fatalf("a removed tail must be detected: %v", err)
	}
	if _, err := Open(dir, 0, nil); err == nil {
		t.Fatal("Open must not chain onto a shortened tail")
	}

	dir, p = mk(t)
	put(p, lines(p)[1:])
	if _, err := Verify(dir); err == nil || !strings.Contains(err.Error(), "not removed by retention") {
		t.Fatalf("a removed head that retention did not remove must be detected: %v", err)
	}

	dir, p = mk(t)
	ls := lines(p)
	ls[1] = strings.Replace(ls[1], `"v":1,`, `"v":1,"extra":"x",`, 1)
	put(p, ls)
	if _, err := Verify(dir); err == nil {
		t.Fatal("an unknown field must be rejected")
	}
}

// shortWriter writes half of each buffer and then reports a full disk.
type shortWriter struct{ f *os.File }

func (w shortWriter) Write(b []byte) (int, error) {
	n, _ := w.f.Write(b[:len(b)/2])
	return n, syscall.ENOSPC
}
func (w shortWriter) Sync() error  { return w.f.Sync() }
func (w shortWriter) Close() error { return w.f.Close() }

func TestDiskFullMidWriteRollsBackAndReopens(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "audit")
	clock := fixedClock(time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC))
	l, err := Open(dir, 0, clock)
	if err != nil {
		t.Fatal(err)
	}
	writeN(t, l, 2, "cb-1")
	prev := openAppendFile
	openAppendFile = func(path string) (appendFile, error) {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		return shortWriter{f}, err
	}
	_, err = l.Append(Record{SessionID: "cb-1", Actor: "agent", IntendedAction: "click", Class: "W", ResultingAction: "pending"})
	openAppendFile = prev
	if err == nil {
		t.Fatal("a short write must fail")
	}
	// The next record (for example the user's Stop) is refused in this
	// process: no sequence number is reused.
	if _, err := l.Append(Record{Actor: "user", IntendedAction: "stop", Class: "H", ResultingAction: "ok"}); !errors.Is(err, ErrLogFailed) {
		t.Fatalf("append after a failed write: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "2026-11.jsonl")); !strings.HasSuffix(string(b), "\n") {
		t.Fatal("the partial record must be removed")
	}
	l2, err := Open(dir, 0, clock)
	if err != nil {
		t.Fatalf("reopen after a failed write: %v", err)
	}
	r, err := l2.Append(Record{Actor: "user", IntendedAction: "stop", Class: "H", ResultingAction: "ok"})
	if err != nil || r.Seq != 3 {
		t.Fatalf("append after reopen: %+v %v", r, err)
	}
	if res, err := Verify(dir); err != nil || res.Records != 3 {
		t.Fatalf("verify: %+v %v", res, err)
	}
}

// A write landing between listing the month files and reading the anchor
// (a new month file appears) must not read as "removed from the end":
// Verify re-checks once (#1585).
func TestVerifyRetriesOnceOnConcurrentWrite(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "audit")
	l, err := Open(dir, 0, fixedClock(time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC)))
	if err != nil {
		t.Fatal(err)
	}
	writeN(t, l, 2, "cb-1")
	// The write that races the verify: a December month file with the next
	// record, and the anchor pointing at it.
	l2, err := Open(dir, 0, fixedClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)))
	if err != nil {
		t.Fatal(err)
	}
	writeN(t, l2, 1, "cb-1")
	prev := listMonthFiles
	var calls int
	listMonthFiles = func(d string) ([]string, error) {
		calls++
		files, err := prev(d)
		if err != nil || calls > 1 {
			return files, err
		}
		return files[:len(files)-1], nil // the new month file is not there yet
	}
	defer func() { listMonthFiles = prev }()
	res, err := Verify(dir)
	if err != nil {
		t.Fatalf("verify during a write must retry, not report tampering: %v", err)
	}
	if res.Records != 3 || res.LastSeq != 3 {
		t.Fatalf("verify result: %+v", res)
	}
	if calls != 2 {
		t.Fatalf("want exactly one retry, got %d listings", calls)
	}
	// A genuinely removed tail still fails after the retry.
	listMonthFiles = prev
	files, _ := prev(dir)
	_ = os.Remove(files[1])
	b, _ := os.ReadFile(files[0])
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	_ = os.WriteFile(files[0], []byte(strings.Join(lines[:1], "\n")+"\n"), 0o600)
	if _, err := Verify(dir); err == nil || !strings.Contains(err.Error(), "removed from the end") {
		t.Fatalf("a removed tail must still be detected: %v", err)
	}
}

// A verify running while a writer is mid-append reads up to the last complete
// line instead of reporting a corrupt record (#1585).
func TestVerifyDuringWriteReadsUpToLastCompleteLine(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "audit")
	l, err := Open(dir, 0, fixedClock(time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)))
	if err != nil {
		t.Fatal(err)
	}
	writeN(t, l, 2, "cb-1")
	p := filepath.Join(dir, "2026-11.jsonl")
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o600)
	_, _ = f.WriteString(`{"v":1,"seq":3,"created_at":"2026-11-`)
	f.Close()
	res, err := Verify(dir)
	if err != nil {
		t.Fatalf("verify during a write must not report corruption: %v", err)
	}
	if res.Records != 2 || res.LastSeq != 2 {
		t.Fatalf("verify result: %+v", res)
	}
	recs, err := Read(dir, Filter{})
	if err != nil || len(recs) != 2 {
		t.Fatalf("read during a write: %d records, %v", len(recs), err)
	}
}

// Refusals that happen before the owner exists go to the unchained refusal
// log, never to the chain (#1585).
func TestAppendRefusalWritesUnchainedLog(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "audit")
	now := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	if err := AppendRefusal(dir, Record{Actor: "agent", IntendedAction: "click", Class: "W", ResultingAction: "refused", Error: "no session"}, now); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, RefusalFileName))
	if err != nil {
		t.Fatal(err)
	}
	var r Record
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	if r.V != 1 || r.Source != "local" || r.Seq != 0 || r.Hash != "" || r.PrevHash != "" || r.ResultingAction != "refused" || r.CreatedAt == "" {
		t.Fatalf("refusal record: %+v", r)
	}
	// The monthly chain ignores it: no records, and verify stays happy.
	if files, _ := monthFiles(dir); len(files) != 0 {
		t.Fatalf("refusals must not become chain files: %v", files)
	}
	res, err := Verify(dir)
	if err != nil || res.Records != 0 {
		t.Fatalf("verify with only refusals: %+v %v", res, err)
	}
}

// maxLineLen is the longest line in a JSONL file, i.e. the largest single
// record written.
func maxLineLen(b []byte) int64 {
	max := 0
	for _, line := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		if len(line) > max {
			max = len(line)
		}
	}
	return int64(max)
}

// The unchained refusal log is bounded: past a fixed cap it rotates to a
// single refusals.jsonl.1, so repeated refused calls cannot fill the disk
// (#1585).
func TestAppendRefusalRotatesAtCap(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "audit")
	now := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	cur := filepath.Join(dir, RefusalFileName)
	rot := refusalRotatedPath(dir)
	rec := Record{Actor: "agent", IntendedAction: "click", Class: "W", ResultingAction: "refused", Error: "no owner"}
	// Append until the log has rotated twice, so the second rotation replaces
	// the first refusals.jsonl.1 rather than adding a third file.
	var prev int64
	rotations := 0
	for i := 0; rotations < 2; i++ {
		if i > 100000 {
			t.Fatal("the refusal log never rotated")
		}
		if err := AppendRefusal(dir, rec, now); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(cur)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Size() < prev {
			rotations++
		}
		prev = fi.Size()
	}
	refusals, err := filepath.Glob(filepath.Join(dir, RefusalFileName+"*"))
	if err != nil || len(refusals) != 2 {
		t.Fatalf("want exactly the current and one rotated refusal file, got %v (%v)", refusals, err)
	}
	curData, err := os.ReadFile(cur)
	if err != nil {
		t.Fatal(err)
	}
	rotData, err := os.ReadFile(rot)
	if err != nil {
		t.Fatal(err)
	}
	one := maxLineLen(curData)
	if one == 0 {
		t.Fatal("the live refusal file should hold the record written after rotation")
	}
	if int64(len(curData)) > refusalFileCap+one {
		t.Fatalf("live refusal file is %d bytes, over the cap plus one record (%d + %d)", len(curData), refusalFileCap, one)
	}
	if int64(len(rotData)) < refusalFileCap || int64(len(rotData)) > refusalFileCap+one {
		t.Fatalf("rotated refusal file is %d bytes, want between the cap and the cap plus one record (%d + %d)", len(rotData), refusalFileCap, one)
	}
	for _, data := range [][]byte{curData, rotData} {
		for i, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
			var r Record
			if err := json.Unmarshal([]byte(line), &r); err != nil {
				t.Fatalf("refusal line %d is not a record: %v", i+1, err)
			}
		}
	}
	// Neither refusal file is part of the chain.
	if files, err := monthFiles(dir); err != nil || len(files) != 0 {
		t.Fatalf("refusal files must not become chain files: %v %v", files, err)
	}
	if res, err := Verify(dir); err != nil || res.Records != 0 {
		t.Fatalf("verify with rotated refusals: %+v %v", res, err)
	}
}

// Open's retention pass removes the unchained refusal logs once their mtime is
// older than the retention window, and keeps recent ones (#1585).
func TestOpenRetentionRemovesStaleRefusalLogs(t *testing.T) {
	now := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	mk := func(t *testing.T) (dir, cur, rot string) {
		t.Helper()
		dir = filepath.Join(t.TempDir(), "audit")
		rec := Record{Actor: "agent", IntendedAction: "click", Class: "W", ResultingAction: "refused"}
		if err := AppendRefusal(dir, rec, now); err != nil {
			t.Fatal(err)
		}
		cur = filepath.Join(dir, RefusalFileName)
		rot = refusalRotatedPath(dir)
		if err := os.Rename(cur, rot); err != nil {
			t.Fatal(err)
		}
		if err := AppendRefusal(dir, rec, now); err != nil {
			t.Fatal(err)
		}
		return dir, cur, rot
	}
	touch := func(t *testing.T, p string, at time.Time) {
		t.Helper()
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("stale", func(t *testing.T) {
		dir, cur, rot := mk(t)
		old := now.Add(-DefaultRetention - 24*time.Hour)
		touch(t, cur, old)
		touch(t, rot, old)
		if _, err := Open(dir, 0, fixedClock(now)); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{cur, rot} {
			if _, err := os.Stat(p); !os.IsNotExist(err) {
				t.Fatalf("%s should be removed as stale: %v", filepath.Base(p), err)
			}
		}
		if res, err := Verify(dir); err != nil || res.Records != 0 {
			t.Fatalf("verify after refusal retention: %+v %v", res, err)
		}
	})

	t.Run("recent", func(t *testing.T) {
		dir, cur, rot := mk(t)
		recent := now.Add(-time.Hour)
		touch(t, cur, recent)
		touch(t, rot, recent)
		if _, err := Open(dir, 0, fixedClock(now)); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{cur, rot} {
			if _, err := os.Stat(p); err != nil {
				t.Fatalf("%s should be kept: %v", filepath.Base(p), err)
			}
		}
	})
}

// Goal and Selector stay readable but bounded (#1585).
func TestAppendBoundsGoalAndSelector(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "audit")
	l, err := Open(dir, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("s", 5000)
	r, err := l.Append(Record{Actor: "agent", IntendedAction: "click", Class: "W", ResultingAction: "ok", Goal: long, Selector: long})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Goal) > 303 || len(r.Selector) > 303 || !strings.HasSuffix(r.Goal, "...") {
		t.Fatalf("goal/selector not bounded: %d %d", len(r.Goal), len(r.Selector))
	}
	recs, _ := Read(dir, Filter{})
	if len(recs) != 1 || recs[0].Goal != r.Goal || recs[0].Selector != r.Selector {
		t.Fatalf("bounded values must read back: %+v", recs)
	}
}

func TestAnchorLagAndFullRetentionResume(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "audit")
	l, err := Open(dir, 0, fixedClock(time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC)))
	if err != nil {
		t.Fatal(err)
	}
	writeN(t, l, 3, "cb-1")
	// A stale anchor (two records behind, e.g. failed anchor writes) is fine
	// while the anchored record is still there with its hash.
	a, _ := readAnchor(dir)
	recs, _ := Read(dir, Filter{})
	a.HeadSeq, a.HeadHash = recs[0].Seq, recs[0].Hash
	_ = writeAnchor(dir, a)
	if _, err := Verify(dir); err != nil {
		t.Fatalf("a lagging anchor must verify: %v", err)
	}
	if _, err := Open(dir, 0, fixedClock(time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC))); err != nil {
		t.Fatalf("a lagging anchor must open: %v", err)
	}
	// Retention removes every month: the chain resumes from the anchor.
	l2, err := Open(dir, 0, fixedClock(time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC)))
	if err != nil {
		t.Fatal(err)
	}
	writeN(t, l2, 1, "cb-1") // anchor head back at seq 4
	l3, err := Open(dir, 0, fixedClock(time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC)))
	if err != nil {
		t.Fatalf("open after every month was removed: %v", err)
	}
	if files, _ := monthFiles(dir); len(files) != 0 {
		t.Fatalf("retention should have removed every month: %v", files)
	}
	r, err := l3.Append(Record{Actor: "agent", IntendedAction: "start", Class: "L", ResultingAction: "ok"})
	if err != nil || r.Seq != 5 {
		t.Fatalf("the chain must continue from the anchor: %+v %v", r, err)
	}
	if res, err := Verify(dir); err != nil || !res.Truncated || res.FirstSeq != 5 {
		t.Fatalf("verify after full retention: %+v %v", res, err)
	}
}
