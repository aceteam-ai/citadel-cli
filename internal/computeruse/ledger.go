// Package computeruse holds the node side of the NOCA computer-use runtime
// (aceteam-ai/citadel-cli#1214 S7).
//
// ledger.go is the controller action ledger (design section 7): one
// append-only JSONL file per task, each record carrying the SHA-256 of the
// record before it, so an edited, removed or reordered record is detectable.
// A record holds metadata and hashes only. A request or response body, typed
// text or a query string never reaches it: callers pass a body hash and
// length, free-text fields are closed to a token alphabet, and the route is
// stored as a path with its query reduced to a hash.
//
// The ledger is written BEFORE the call it describes is forwarded, so any
// error from Append or Open is a refusal: the caller must not forward the call
// and must fail the task rather than run untraced.
//
// The chain detects tampering after the fact. It does not stop a hostile
// process running as the same OS user from rewriting the whole file; the head
// hash is bound into the signed task receipt so the node's own signature
// covers it.
package computeruse

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/aep"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// ensureLedgerDir creates or verifies the owner-only ledger directory.
var ensureLedgerDir = platform.EnsurePrivateDir

// Record kinds. A "call" is written before the forward; a "result" links back
// to its call through PendingSeq and carries the outcome.
const (
	KindCall   = "call"
	KindResult = "result"
)

// Route classes the controller face decides (observe-class routes are the only
// ones an observe task may forward).
const (
	ClassObserve = "observe"
	ClassAct     = "act"
)

const (
	maxRouteLen = 256
	maxLineLen  = 64 * 1024
)

var tokenRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)
var taskIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
var sha256HexRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Entry is what a caller supplies for one record.
type Entry struct {
	Kind    string // KindCall or KindResult
	Service string // controller service token, e.g. browser, terminal, desktop
	Method  string // HTTP method
	// Route is the controller route. Only its path is kept; a query string is
	// replaced by QueryHash.
	Route string
	Class string // ClassObserve or ClassAct
	// ApprovalMode is the task's mode (observe, ask, auto); RequestID is the
	// approval request an act-class call rode on, when there is one.
	ApprovalMode string
	RequestID    string
	// Status is the HTTP status of a result record.
	Status int
	// Outcome is a closed token for a result: forwarded, refused, error.
	Outcome string
	// BodySHA256 and BodyLen describe the request (call) or response (result)
	// body. Use HashBody. The body itself is never passed here.
	BodySHA256 string
	BodyLen    int64
	// PendingSeq links a result to the call record written before the forward.
	PendingSeq int64
}

// Record is one line of the ledger.
type Record struct {
	V            int    `json:"v"`
	Seq          int64  `json:"seq"`
	CreatedAt    string `json:"created_at"`
	TaskID       string `json:"task_id"`
	Kind         string `json:"kind"`
	Service      string `json:"service"`
	Method       string `json:"method"`
	Route        string `json:"route"`
	QueryHash    string `json:"query_hash,omitempty"`
	Class        string `json:"class"`
	ApprovalMode string `json:"approval_mode"`
	RequestID    string `json:"request_id,omitempty"`
	Status       int    `json:"status,omitempty"`
	Outcome      string `json:"outcome,omitempty"`
	BodySHA256   string `json:"body_sha256,omitempty"`
	BodyLen      int64  `json:"body_len,omitempty"`
	PendingSeq   int64  `json:"pending_seq,omitempty"`
	PrevHash     string `json:"prev_hash"`
	Hash         string `json:"hash"`
}

// HashBody returns the hex SHA-256 and length of a body, for Entry.
func HashBody(b []byte) (string, int64) {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), int64(len(b))
}

// hashRecord is the SHA-256 of the record's RFC 8785 canonical JSON with Hash
// empty, through the same canonicalizer as AEP receipts and the local audit
// log, so a verifier in any language can recompute it.
func hashRecord(r Record) (string, error) {
	r.Hash = ""
	b, err := aep.CanonicalizeJCS(r)
	if err != nil {
		return "", fmt.Errorf("canonicalize ledger record: %w", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// buildRecord validates e and returns the record without chain fields. Every
// string that reaches the file is either a token, a hash or a bounded path.
func buildRecord(taskID string, e Entry) (Record, error) {
	r := Record{V: 1, TaskID: taskID, Kind: e.Kind, Method: e.Method, Class: e.Class, Status: e.Status,
		Outcome: e.Outcome, BodySHA256: e.BodySHA256, BodyLen: e.BodyLen, PendingSeq: e.PendingSeq,
		Service: e.Service, ApprovalMode: e.ApprovalMode, RequestID: e.RequestID}
	switch e.Kind {
	case KindCall:
		if e.Status != 0 || e.Outcome != "" || e.PendingSeq != 0 {
			return r, errors.New("a call record carries no status, outcome or pending seq")
		}
	case KindResult:
		if e.PendingSeq <= 0 || e.Outcome == "" {
			return r, errors.New("a result record needs the pending seq and an outcome")
		}
	default:
		return r, fmt.Errorf("unknown ledger kind %q", e.Kind)
	}
	if e.Class != ClassObserve && e.Class != ClassAct {
		return r, fmt.Errorf("unknown route class %q", e.Class)
	}
	for name, v := range map[string]string{"service": e.Service, "method": e.Method, "approval_mode": e.ApprovalMode} {
		if !tokenRE.MatchString(v) {
			return r, fmt.Errorf("ledger %s must be a short token", name)
		}
	}
	for name, v := range map[string]string{"request_id": e.RequestID, "outcome": e.Outcome} {
		if v != "" && !tokenRE.MatchString(v) {
			return r, fmt.Errorf("ledger %s must be a short token", name)
		}
	}
	if e.BodySHA256 != "" && !sha256HexRE.MatchString(e.BodySHA256) {
		return r, errors.New("ledger body hash must be a hex SHA-256")
	}
	if e.BodyLen < 0 || (e.BodyLen > 0 && e.BodySHA256 == "") {
		return r, errors.New("ledger body length needs its hash")
	}
	u, err := url.Parse(e.Route)
	if err != nil || !strings.HasPrefix(e.Route, "/") || u.Host != "" || u.Scheme != "" {
		return r, errors.New("ledger route must be an absolute path")
	}
	r.Route = u.EscapedPath()
	if len(r.Route) > maxRouteLen || strings.ContainsAny(r.Route, " \t\r\n") {
		return r, errors.New("ledger route is too long or malformed")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		sum := sha256.Sum256([]byte(u.RawQuery + "#" + u.Fragment))
		r.QueryHash = hex.EncodeToString(sum[:8])
	}
	return r, nil
}

// ErrLedgerFailed is returned by Append after a write failed: the ledger
// refuses further records in this process, so a sequence number is never
// reused and nothing is chained onto a record that may not be on disk.
var ErrLedgerFailed = errors.New("the action ledger stopped after a failed write")

// appendFile is the slice of *os.File Append uses; a seam so tests can
// simulate a disk filling up mid-write.
type appendFile interface {
	Write([]byte) (int, error)
	Sync() error
	Close() error
}

var openAppendFile = func(path string) (appendFile, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
}

// Ledger is one task's open action ledger.
type Ledger struct {
	path   string
	taskID string
	now    func() time.Time

	mu     sync.Mutex
	seq    int64
	prev   string
	failed error
}

// Open opens (creating) the task's ledger under dir and resumes the chain. An
// existing file that does not verify, including one with a torn final line,
// is an error: appending to a chain that cannot be checked would hide the
// break, and the task must fail rather than run untraced.
func Open(dir, taskID string, now func() time.Time) (*Ledger, error) {
	if !taskIDRE.MatchString(taskID) {
		return nil, errors.New("ledger task id must be a short lowercase token")
	}
	if now == nil {
		now = time.Now
	}
	if err := ensureLedgerDir(dir); err != nil {
		return nil, fmt.Errorf("ledger dir %s: %w", dir, err)
	}
	l := &Ledger{path: filepath.Join(dir, taskID+".jsonl"), taskID: taskID, now: now}
	fi, err := os.Lstat(l.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return l, nil
	case err != nil:
		return nil, fmt.Errorf("stat ledger: %w", err)
	case !fi.Mode().IsRegular():
		return nil, errors.New("ledger path is not a regular file")
	case runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0:
		return nil, errors.New("ledger file is accessible to other users")
	}
	res, err := Verify(l.path)
	if err != nil {
		return nil, fmt.Errorf("existing ledger does not verify: %w", err)
	}
	l.seq, l.prev = res.HeadSeq, res.HeadHash
	return l, nil
}

// Path is the ledger file.
func (l *Ledger) Path() string { return l.path }

// Head is the newest record's sequence number and hash ("" before any
// record), for binding into the task receipt.
func (l *Ledger) Head() (int64, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.seq, l.prev
}

// Append validates e, chains it and writes it durably. Any error is a refusal:
// the caller must not forward the call it describes. If the write or sync
// fails the partial record is truncated away and the ledger stops accepting
// records.
func (l *Ledger) Append(e Entry) (Record, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failed != nil {
		return Record{}, fmt.Errorf("%w: %v", ErrLedgerFailed, l.failed)
	}
	r, err := buildRecord(l.taskID, e)
	if err != nil {
		return Record{}, err
	}
	if e.Kind == KindResult && e.PendingSeq > l.seq {
		return Record{}, errors.New("a result record must follow its call")
	}
	r.Seq = l.seq + 1
	r.CreatedAt = l.now().UTC().Format(time.RFC3339Nano)
	r.PrevHash = l.prev
	if r.Hash, err = hashRecord(r); err != nil {
		return Record{}, err
	}
	line, err := json.Marshal(r)
	if err != nil {
		return Record{}, err
	}
	var before int64
	if fi, err := os.Stat(l.path); err == nil {
		before = fi.Size()
	} else if !errors.Is(err, os.ErrNotExist) {
		return Record{}, fmt.Errorf("stat ledger: %w", err)
	}
	f, err := openAppendFile(l.path)
	if err != nil {
		return Record{}, fmt.Errorf("open ledger: %w", err)
	}
	fail := func(what string, cause error) (Record, error) {
		_ = f.Close()
		if terr := os.Truncate(l.path, before); terr != nil {
			cause = fmt.Errorf("%v; and could not remove the partial record: %v", cause, terr)
		}
		l.failed = fmt.Errorf("%s: %w", what, cause)
		return Record{}, l.failed
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		return fail("write ledger", err)
	}
	if err := f.Sync(); err != nil {
		return fail("sync ledger", err)
	}
	if err := f.Close(); err != nil {
		return fail("close ledger", err)
	}
	l.seq, l.prev = r.Seq, r.Hash
	return r, nil
}

// VerifyResult summarizes a chain check.
type VerifyResult struct {
	Records  int
	HeadSeq  int64
	HeadHash string
}

// Verify recomputes every hash and link of a ledger file and returns the
// first problem, naming the line. A final line without its newline (a torn
// tail) is an error. Removing whole records from the end leaves a valid
// chain, so a caller that holds a head hash (the receipt) compares it to
// HeadHash.
func Verify(path string) (VerifyResult, error) {
	var res VerifyResult
	data, err := os.ReadFile(path)
	if err != nil {
		return res, err
	}
	taskID := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	if len(data) > 0 && data[len(data)-1] != '\n' {
		return res, errors.New("the final line is incomplete (torn tail)")
	}
	rd := bytes.NewReader(data)
	for n := 1; ; n++ {
		line, err := readLine(rd)
		if errors.Is(err, io.EOF) {
			return res, nil
		}
		if err != nil {
			return res, fmt.Errorf("line %d: %w", n, err)
		}
		var r Record
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&r); err != nil || dec.More() {
			return res, fmt.Errorf("line %d: not a valid record", n)
		}
		where := fmt.Sprintf("line %d (seq %d)", n, r.Seq)
		if got, herr := hashRecord(r); herr != nil || got != r.Hash {
			return res, fmt.Errorf("%s: record was modified (hash mismatch)", where)
		}
		if r.TaskID != taskID {
			return res, fmt.Errorf("%s: record belongs to another task", where)
		}
		if r.PrevHash != res.HeadHash {
			return res, fmt.Errorf("%s: chain broken (a record before it was removed, edited or reordered)", where)
		}
		if r.Seq != res.HeadSeq+1 {
			return res, fmt.Errorf("%s: sequence jumps from %d", where, res.HeadSeq)
		}
		res.Records, res.HeadSeq, res.HeadHash = res.Records+1, r.Seq, r.Hash
	}
}

// readLine returns the next newline-terminated line without its newline, or
// io.EOF at the end. Verify has already checked the file ends in a newline.
func readLine(rd *bytes.Reader) ([]byte, error) {
	var out []byte
	for {
		b, err := rd.ReadByte()
		if err != nil {
			if len(out) == 0 {
				return nil, io.EOF
			}
			return nil, errors.New("incomplete line")
		}
		if b == '\n' {
			return out, nil
		}
		if len(out) >= maxLineLen {
			return nil, errors.New("line is too long")
		}
		out = append(out, b)
	}
}
