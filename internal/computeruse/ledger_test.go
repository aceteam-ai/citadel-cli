package computeruse

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixedNow() time.Time { return time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC) }

func call(route string) Entry {
	h, n := HashBody([]byte("body"))
	return Entry{Kind: KindCall, Service: "desktop", Method: "POST", Route: route, Class: ClassAct,
		ApprovalMode: "ask", RequestID: "req-1", BodySHA256: h, BodyLen: n}
}

func openT(t *testing.T) (*Ledger, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "ledger")
	l, err := Open(dir, "task-1", fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	return l, dir
}

func fill(t *testing.T, l *Ledger, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if _, err := l.Append(call("/api/click")); err != nil {
			t.Fatal(err)
		}
	}
}

func TestChainVerifiesAndResumes(t *testing.T) {
	l, dir := openT(t)
	fill(t, l, 3)
	c, err := l.Append(call("/api/type"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Append(Entry{Kind: KindResult, Service: "desktop", Method: "POST", Route: "/api/type",
		Class: ClassAct, ApprovalMode: "ask", Status: 200, Outcome: "forwarded", PendingSeq: c.Seq}); err != nil {
		t.Fatal(err)
	}
	res, err := Verify(l.Path())
	if err != nil || res.Records != 5 {
		t.Fatalf("verify: %+v %v", res, err)
	}
	seq, head := l.Head()
	if seq != 5 || head != res.HeadHash {
		t.Fatalf("head mismatch %d %s", seq, head)
	}
	l2, err := Open(dir, "task-1", fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	r, err := l2.Append(call("/api/key"))
	if err != nil || r.Seq != 6 || r.PrevHash != head {
		t.Fatalf("resume: %+v %v", r, err)
	}
	if _, err := Verify(l.Path()); err != nil {
		t.Fatal(err)
	}
}

func TestTamperedRecordDetected(t *testing.T) {
	l, dir := openT(t)
	fill(t, l, 3)
	data, _ := os.ReadFile(l.Path())
	tampered := strings.Replace(string(data), `"class":"act"`, `"class":"observe"`, 1)
	if tampered == string(data) {
		t.Fatal("fixture did not change")
	}
	os.WriteFile(l.Path(), []byte(tampered), 0o600)
	if _, err := Verify(l.Path()); err == nil || !strings.Contains(err.Error(), "modified") {
		t.Fatalf("want modified, got %v", err)
	}
	if _, err := Open(dir, "task-1", fixedNow); err == nil {
		t.Fatal("open must refuse a ledger that does not verify")
	}
}

func TestRemovedMiddleRecordBreaksChain(t *testing.T) {
	l, _ := openT(t)
	fill(t, l, 3)
	data, _ := os.ReadFile(l.Path())
	lines := strings.SplitAfter(string(data), "\n")
	os.WriteFile(l.Path(), []byte(lines[0]+lines[2]), 0o600)
	if _, err := Verify(l.Path()); err == nil || !strings.Contains(err.Error(), "chain broken") {
		t.Fatalf("want chain broken, got %v", err)
	}
}

func TestTornTailDetected(t *testing.T) {
	l, dir := openT(t)
	fill(t, l, 2)
	data, _ := os.ReadFile(l.Path())
	os.WriteFile(l.Path(), data[:len(data)-10], 0o600)
	if _, err := Verify(l.Path()); err == nil || !strings.Contains(err.Error(), "torn tail") {
		t.Fatalf("want torn tail, got %v", err)
	}
	if _, err := Open(dir, "task-1", fixedNow); err == nil {
		t.Fatal("open must refuse a torn ledger")
	}
}

func TestBodiesAndQueriesNeverStored(t *testing.T) {
	l, _ := openT(t)
	const sentinel = "SENTINEL-typed-secret-9f3"
	body := []byte(`{"text":"` + sentinel + `"}`)
	h, n := HashBody(body)
	e := Entry{Kind: KindCall, Service: "terminal", Method: "POST", Route: "/api/type?q=" + sentinel,
		Class: ClassAct, ApprovalMode: "auto", BodySHA256: h, BodyLen: n}
	r, err := l.Append(e)
	if err != nil {
		t.Fatal(err)
	}
	if r.QueryHash == "" || r.Route != "/api/type" {
		t.Fatalf("query not reduced: %+v", r)
	}
	data, _ := os.ReadFile(l.Path())
	if strings.Contains(string(data), sentinel) {
		t.Fatal("ledger file contains the sentinel")
	}
	// Free text cannot be smuggled through a token field.
	bad := e
	bad.Route = "/api/type"
	bad.RequestID = "typed " + sentinel
	if _, err := l.Append(bad); err == nil {
		t.Fatal("a non-token request id must be refused")
	}
	data, _ = os.ReadFile(l.Path())
	if strings.Contains(string(data), sentinel) {
		t.Fatal("refused entry reached the file")
	}
}

func TestValidationRefusals(t *testing.T) {
	l, _ := openT(t)
	cases := map[string]func(*Entry){
		"class":   func(e *Entry) { e.Class = "write" },
		"kind":    func(e *Entry) { e.Kind = "x" },
		"route":   func(e *Entry) { e.Route = "http://host/a" },
		"hash":    func(e *Entry) { e.BodySHA256 = "abc" },
		"result":  func(e *Entry) { e.Kind = KindResult },
		"seq":     func(e *Entry) { e.Kind, e.Outcome, e.PendingSeq = KindResult, "ok", 99 },
		"service": func(e *Entry) { e.Service = "has space" },
	}
	for name, mut := range cases {
		e := call("/api/click")
		mut(&e)
		if _, err := l.Append(e); err == nil {
			t.Errorf("%s: want refusal", name)
		}
	}
	if seq, _ := l.Head(); seq != 0 {
		t.Fatalf("refused entries advanced the chain: %d", seq)
	}
}

type failFile struct{ writeErr error }

func (f failFile) Write(b []byte) (int, error) { return len(b) / 2, f.writeErr }
func (failFile) Sync() error                   { return nil }
func (failFile) Close() error                  { return nil }

func TestFailedWriteReturnsErrorAndStops(t *testing.T) {
	l, _ := openT(t)
	fill(t, l, 1)
	orig := openAppendFile
	defer func() { openAppendFile = orig }()
	openAppendFile = func(path string) (appendFile, error) {
		// Leave a partial line behind, as a full disk would.
		f, _ := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
		f.WriteString(`{"partial`)
		f.Close()
		return failFile{writeErr: errors.New("no space left on device")}, nil
	}
	if _, err := l.Append(call("/api/click")); err == nil {
		t.Fatal("want a write error")
	}
	openAppendFile = orig
	if _, err := l.Append(call("/api/click")); !errors.Is(err, ErrLedgerFailed) {
		t.Fatalf("want ErrLedgerFailed, got %v", err)
	}
	if _, err := Verify(l.Path()); err != nil {
		t.Fatalf("partial record must be removed: %v", err)
	}
}

func TestOpenRefusesBadTaskIDAndOpenPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ledger")
	for _, id := range []string{"", "../x", "A", "a/b"} {
		if _, err := Open(dir, id, nil); err == nil {
			t.Errorf("id %q must be refused", id)
		}
	}
	l, err := Open(dir, "t1", nil)
	if err != nil {
		t.Fatal(err)
	}
	fill(t, l, 1)
	fi, _ := os.Stat(l.Path())
	if fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("ledger file is not owner-only: %v", fi.Mode())
	}
	os.Chmod(l.Path(), 0o644)
	if _, err := Open(dir, "t1", nil); err == nil {
		t.Fatal("a group-readable ledger must be refused")
	}
}
